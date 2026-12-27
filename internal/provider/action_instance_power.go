package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/action/timeouts"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/action"
	"github.com/hashicorp/terraform-plugin-framework/action/schema"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/instance"
)

var (
	_ action.Action               = (*instancePowerAction)(nil)
	_ action.ActionWithConfigure  = (*instancePowerAction)(nil)
	_ action.ActionWithModifyPlan = (*instancePowerAction)(nil)
)

func newInstancePowerAction() action.Action {
	return &instancePowerAction{}
}

type instancePowerAction struct{ meta *Meta }

type instancePowerModel struct {
	Region     types.String   `tfsdk:"region"`
	Project    types.String   `tfsdk:"project"`
	InstanceID types.String   `tfsdk:"instance_id"`
	ServerSlug types.String   `tfsdk:"server_slug"`
	Action     types.String   `tfsdk:"action"`
	Timeouts   timeouts.Value `tfsdk:"timeouts"`
}

var powerActions = []string{"powerOn", "powerOff", "powerCycle", "gracefulShutdown", "gracefulRestart", "forceRestart"}

const (
	powerTargetUnreachable  = "POWER_TARGET_UNREACHABLE"
	powerActionInFlight     = "POWER_ACTION_IN_FLIGHT"
	powerTargetUnidentified = "POWER_TARGET_UNIDENTIFIED"
	powerActionUnsupported  = "POWER_ACTION_UNSUPPORTED"
	reservationDrifted      = "RESERVATION_DRIFTED"
)

func (a *instancePowerAction) Metadata(_ context.Context, _ action.MetadataRequest, resp *action.MetadataResponse) {
	resp.TypeName = ResourceName(instancePowerActionSuffix)
}

func (a *instancePowerAction) Schema(ctx context.Context, _ action.SchemaRequest, resp *action.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Powers the machine an instance occupies on, off, or through a restart. Invoke it by name with " +
			"`terraform apply -invoke=action." +
			ResourceName(instancePowerActionSuffix) +
			".<name>`, or bind it to a resource with `action_trigger`. Actions need Terraform 1.14 or " +
			"later.\n\nThe platform accepts the action and dispatches it to the machine, and the action ends " +
			"there. The platform returns the instance as it was when the action was submitted. It doesn't " +
			"report when the machine reaches its target state, so the action doesn't wait. A failure the " +
			"platform learns of afterwards, such as the machine's controller refusing it, shows on the `" +
			ResourceName(instanceDataSourceSuffix) +
			"` data source as `last_power_action_error`.\n\nA plan that invokes it reads the instance and " +
			"warns what it will do. The provider checks the instance again before every attempt. " +
			"It can retry a rate limit refusal before acceptance. After accepting a power action, the platform temporarily refuses " +
			"another for the same machine. The action fails, reports the wait time and sends nothing " +
			"further. The provider never repeats an accepted action or one whose outcome is unknown. The " +
			"action fails without changing anything if the instance is missing or deleted. It also fails if " +
			"the platform can't confirm ownership of the machine or the machine lacks power control.\n\nBound " +
			"to a resource with `action_trigger`, it runs each time one of the trigger's `events` happens " +
			"to that resource, not once. `after_update` runs the action on each in-place resource update. A " +
			"power cycle bound to an instance group cycles the machine each time apply updates the group in " +
			"place. With `after_create` it runs on a create and on every replacement. It doesn't run on an " +
			"apply that leaves the resource unchanged. Before Terraform 1.16 no event fires on a destroy. " +
			"From 1.16, `before_destroy` and `after_destroy` run it on a destroy and on every replacement. " +
			"A `condition` on the trigger narrows any of these.",
		Attributes: map[string]schema.Attribute{
			"instance_id": schema.StringAttribute{
				Required: true,
				MarkdownDescription: "The instance whose machine to act on, as the `" +
					ResourceName(instancesDataSourceSuffix) + "` data source reports its `id`.",
				Validators: []validator.String{urlSafeIdentifier, stringvalidator.RegexMatches(instanceIDPattern,
					"must be inst- and 32 lower-case hex digits, as the instances data source reports it")},
			},
			"server_slug": schema.StringAttribute{
				Optional: true,
				MarkdownDescription: "An optional check on the machine's registered name. " +
					"Use `instances[0].server_slug` for the first instance. " +
					"If you set it, the name must match before each attempt. " +
					"The provider always checks the instance ID and UID.",
				Validators: []validator.String{stringvalidator.RegexMatches(regexp.MustCompile(`[\p{L}\p{N}]`),
					"must contain at least one letter or digit")},
			},
			nameAction: schema.StringAttribute{
				Required: true,
				MarkdownDescription: "What to do to the machine: " +
					enumProse(powerActions) + ". The graceful ones ask " +
					"the operating system to shut down or restart, and the others act on the power itself.",
				Validators: []validator.String{stringvalidator.OneOf(powerActions...)},
			},
			nameRegion: schema.StringAttribute{
				Optional:            true,
				MarkdownDescription: "Region the instance is in. Defaults to the provider's `region`.",
				Validators:          []validator.String{urlSafeIdentifier},
			},
			nameProject: schema.StringAttribute{
				Optional:            true,
				MarkdownDescription: "Project the instance is in. Defaults to the provider's `project`.",
				Validators:          []validator.String{urlSafeIdentifier},
			},
		},
		Blocks: map[string]schema.Block{
			nameTimeouts: timeouts.Block(ctx),
		},
	}
	documentActionSchema(&resp.Schema, &resp.Diagnostics)
}

func (a *instancePowerAction) Configure(_ context.Context, req action.ConfigureRequest, resp *action.ConfigureResponse) {
	a.meta = configureMeta(req.ProviderData, &resp.Diagnostics)
}

func (a *instancePowerAction) ModifyPlan(ctx context.Context, req action.ModifyPlanRequest, resp *action.ModifyPlanResponse) {
	if a.meta == nil {
		return
	}
	var data instancePowerModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if !hasKnownValue(data.InstanceID) || !hasKnownValue(data.Action) || data.ServerSlug.IsUnknown() {
		return
	}
	target, ok := knownTarget(a.meta, data.Region, data.Project)
	if !ok {
		return // the invoke reports it
	}
	id := data.InstanceID.ValueString()
	run := powerRun{meta: a.meta, target: target, id: id, server: data.ServerSlug.ValueStringPointer()}
	got, err := run.readTarget(ctx)
	if err != nil {
		addAdvisedError(&resp.Diagnostics, "Could not verify the power target", powerTargetAdvice, err)
		return
	}
	resp.Diagnostics.AddWarning(
		redactDiagnosticText(fmt.Sprintf("Invoking this sends %s to instance %s", data.Action.ValueString(), id)),
		redactDiagnosticText(fmt.Sprintf("Instance `%s` is `%s` on host `%s` as of this plan. The invoke "+
			"sends `%s` to the machine and doesn't wait for it to get there: the platform doesn't report "+
			"when it has.", id, stateString(got.State), deref(got.Hostname),
			data.Action.ValueString())))
}

func (a *instancePowerAction) Invoke(ctx context.Context, req action.InvokeRequest, resp *action.InvokeResponse) {
	var data instancePowerModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}
	target, ok := resolveScope(a.meta, data.Region, data.Project, &resp.Diagnostics)
	if !ok {
		return
	}
	ctx, cancel := withTimeout(ctx, data.Timeouts.Invoke, a.meta.Wait.Timeout, &resp.Diagnostics)
	defer cancel()
	if resp.Diagnostics.HasError() {
		return
	}
	run := powerRun{
		meta: a.meta, target: target,
		id: data.InstanceID.ValueString(), server: data.ServerSlug.ValueStringPointer(), action: data.Action.ValueString(),
		send: resp.SendProgress, diags: &resp.Diagnostics,
	}
	run.power(ctx)
}

type powerRun struct {
	meta   *Meta
	target clusterTarget
	id     string
	server *string
	action string
	send   func(action.InvokeProgressEvent)
	diags  *diag.Diagnostics
}

func (p powerRun) say(ctx context.Context, format string, args ...any) {
	msg := redactDiagnosticText(fmt.Sprintf(format, args...))
	tflog.Info(ctx, msg, map[string]any{"instance": p.id})
	if p.send != nil {
		p.send(action.InvokeProgressEvent{Message: msg})
	}
}

const powerFailed = "Could not send the power action"

const powerTargetAdvice = "Check the instance ID and any server slug you set, then plan again. No power action was dispatched."

func (p powerRun) readTarget(ctx context.Context) (instance.Observation, error) {
	result, err := p.meta.instanceScope().Client.GetInstanceWithResponse(ctx, p.target.region, p.target.project, p.id, nil)
	if err != nil {
		return instance.Observation{}, err
	}
	if err := checkWire(ctx, p.target, p.id, result.Answer.Body, result.Answer.HTTP); err != nil {
		return instance.Observation{}, err
	}
	got := result.Value
	switch {
	case deref(got.Id) != p.id || got.Uid == nil || "inst-"+strings.ReplaceAll(got.Uid.String(), "-", "") != p.id:
		return instance.Observation{}, errors.New("the instance ID and UID do not confirm the requested instance")
	case p.server != nil && (strings.TrimSpace(*p.server) == "" || deref(got.ServerSlug) != *p.server):
		return instance.Observation{}, errors.New("the instance does not identify the requested server")
	}
	if err := powerLifecycleError(got); err != nil {
		return instance.Observation{}, err
	}
	return got, nil
}

func powerLifecycleError(got instance.Observation) error {
	switch {
	case got.DeletedAt != nil || got.State == nil || !got.State.Valid() || *got.State == k0rdent.InstanceStateUnknown:
		return errors.New("the instance does not report a live machine")
	case *got.State == k0rdent.InstanceStateDeleting || *got.State == k0rdent.InstanceStateDeleted || *got.State == k0rdent.InstanceStateDeprovisioning:
		return errors.New("the instance is being released")
	case got.Execution != nil && got.Execution.CompletedAt == nil && got.Execution.Type == k0rdent.InstanceExecutionTypeDeprovision:
		return errors.New("the platform has accepted deprovisioning for the instance")
	}
	return nil
}

func (p powerRun) power(ctx context.Context) {
	first, err := p.readTarget(ctx)
	if err != nil {
		addAdvisedError(p.diags, powerFailed, powerTargetAdvice, err)
		return
	}
	ctx = withPermit(ctx, p.verifyTarget(first))
	p.say(ctx, "Sending %s to instance %s.", p.action, p.id)
	got, err := p.sendPower(ctx)
	if err != nil {
		if check, ok := errors.AsType[powerTargetError](err); ok {
			addAdvisedError(p.diags, powerFailed, powerTargetAdvice, check.error)
			return
		}
		addAdvisedError(p.diags, powerFailed, p.refusalAdvice(err), err)
		return
	}
	state := "an unreported state"
	if got.State != nil {
		state = "`" + string(*got.State) + "`"
	}
	p.say(ctx, "The platform accepted %s for instance %s, which was %s when it was submitted. "+
		"The platform doesn't report when the machine gets there.", p.action, p.id, state)
}

type powerTargetError struct{ error }

func (p powerRun) verifyTarget(first instance.Observation) writePermit {
	return func(ctx context.Context) error {
		now, err := p.readTarget(ctx)
		if err != nil {
			return powerTargetError{err}
		}
		if uidOf(first.ReservationUuid) != uidOf(now.ReservationUuid) ||
			uidOf(first.InstanceGroupUuid) != uidOf(now.InstanceGroupUuid) ||
			uidOf(first.ClusterUuid) != uidOf(now.ClusterUuid) ||
			deref(first.Hostname) != deref(now.Hostname) {
			return powerTargetError{errors.New("the instance's reservation, owner or host changed before dispatch")}
		}
		return nil
	}
}

func (p powerRun) sendPower(ctx context.Context) (instance.Observation, error) {
	return managedWrite(ctx, func(ctx context.Context) (instance.Observation, error) {
		return p.meta.instanceScope().Client.ExecuteInstancePowerAction(ctx, p.target.region, p.target.project, p.id, p.action)
	})
}

func (p powerRun) refusalAdvice(err error) string {
	apiErr, ok := errors.AsType[*k0rdent.APIError](err)
	if !ok || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return p.mayHaveLanded()
	}
	status := apiErr.StatusCode
	switch {
	case status == 0 || status/100 == 2 || status >= 500:
		return p.mayHaveLanded()
	}
	if advice := p.powerReasonAdvice(apiErr); advice != "" {
		return advice
	}
	switch status {
	case http.StatusGone:
		return fmt.Sprintf("Instance `%s` was deleted, so there's no machine to act on, and nothing was sent. "+
			"Remove the action or point `instance_id` at an instance that exists.", p.id)
	case http.StatusNotFound:
		return fmt.Sprintf("There's no instance `%s` in project `%s`, region `%s`, so nothing was sent. Check "+
			"`instance_id`, and `region` and `project` or the provider's.", p.id, p.target.project, p.target.region)
	case http.StatusUnauthorized, http.StatusForbidden:
		return "The platform refused the credential. Nothing was sent. A power action needs a role that may " +
			"change instances in this project."
	}
	return ""
}

func (p powerRun) powerReasonAdvice(apiErr *k0rdent.APIError) string {
	switch {
	case apiErr.HasReason(powerActionInFlight):
		wait := "the platform's guard interval"
		if s, ok := retryAfterSeconds(apiErr); ok {
			wait = fmt.Sprintf("about %d seconds", s)
		}
		return fmt.Sprintf("Another power action on this instance's machine was accepted a short while ago, "+
			"and the platform takes no other until its guard interval passes. `%s` wasn't sent. Invoke the "+
			"action again in %s if it's still wanted: the provider doesn't send it again on its own, since a "+
			"power action sent twice isn't the same as once.", p.action, wait)
	case apiErr.HasReason(reservationDrifted):
		return fmt.Sprintf("The platform can't confirm that the machine instance `%s` records is still its "+
			"own, so it refused rather than act on a machine that might not be. Nothing was sent. Read the "+
			"instance's `state` and `state_message`. If they don't explain it, it's for whoever runs the "+
			"platform.", p.id)
	case apiErr.HasReason(powerTargetUnidentified):
		return "The platform doesn't know this machine's hardware identity yet, so it has nothing to send " +
			"the action to. Nothing was sent. Invoke the action again later."
	case apiErr.HasReason(powerActionUnsupported):
		return "The machine this instance occupies has no power control, and that won't change for this " +
			"machine. Nothing was sent, and invoking again won't help."
	case apiErr.HasReason(powerTargetUnreachable):
		return fmt.Sprintf("Instance `%s` exists, but the platform no longer knows the machine it records. "+
			"Nothing was sent. Read the instance's `state` and `state_message`.", p.id)
	}
	return ""
}

func (p powerRun) mayHaveLanded() string {
	return fmt.Sprintf("`%s` may have reached the platform before the request failed, so it may or may not "+
		"have run. The platform can refuse another power action on this machine for up to its guard "+
		"interval even if this one never ran. Before invoking again, read the instance's "+
		"`last_power_action_error` and check the host itself.", p.action)
}

func retryAfterSeconds(apiErr *k0rdent.APIError) (int, bool) {
	if n, err := strconv.Atoi(apiErr.Header.Get("Retry-After")); err == nil && n >= 0 {
		return n, true
	}
	for _, d := range apiErr.Details {
		meta, ok := d["metadata"].(map[string]any)
		if !ok {
			continue
		}
		if n, ok := meta["retryAfterSeconds"].(float64); ok && n >= 0 {
			return int(n), true
		}
	}
	return 0, false
}
