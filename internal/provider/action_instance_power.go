package provider

import (
	"context"
	"fmt"
	"net/http"
	"strconv"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/action/timeouts"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/action"
	"github.com/hashicorp/terraform-plugin-framework/action/schema"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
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
		MarkdownDescription: "Powers the machine an instance occupies on, off, or through a restart. Invoke " +
			"it by name with `terraform apply -invoke=action." + ResourceName(instancePowerActionSuffix) +
			".<name>`, or bind it to a resource with `action_trigger`. Actions need Terraform 1.14 or later.\n\n" +
			"The platform accepts the action and dispatches it to the machine, and the action ends there. " +
			"It doesn't wait for the machine to get there, because nothing reports when it has: the " +
			"platform's answer is the instance as it was when the action was submitted, and that's the last " +
			"word it gives on an action that succeeds. A failure the platform learns of afterwards, such as " +
			"the machine's controller refusing it, shows on the `" + ResourceName(instanceDataSourceSuffix) +
			"` data source as `last_power_action_error`.\n\n" +
			"A plan that invokes it reads the instance and warns what it will do. The platform refuses a " +
			"second power action on the same machine for a while after one is accepted, and the action " +
			"then fails, says how long to wait, and sends nothing. It's never sent again on its own: a " +
			"power action twice isn't the same as once. It also fails, having done nothing, when the " +
			"instance doesn't exist or was deleted, when the platform can't confirm the machine is still " +
			"this instance's, and when the machine has no power control at all.\n\n" +
			"Bound to a resource with `action_trigger`, it runs each time one of the trigger's `events` " +
			"happens to that resource, not once. With `after_update` it runs on every apply that changes " +
			"the resource in place, so a power cycle bound to an instance group cycles the machine on each " +
			"such change to the group. With `after_create` it runs on a create and on every replacement. " +
			"It doesn't run on an apply that leaves the resource unchanged. Before Terraform 1.16 no event " +
			"fires on a destroy. From 1.16, `before_destroy` and `after_destroy` run it on a destroy and on " +
			"every replacement. A `condition` on the trigger narrows any of these.",
		Attributes: map[string]schema.Attribute{
			"instance_id": schema.StringAttribute{
				Required: true,
				MarkdownDescription: "The instance whose machine to act on, as the `" +
					ResourceName(instancesDataSourceSuffix) + "` data source reports its `id`.",
				Validators: []validator.String{urlSafeIdentifier, stringvalidator.RegexMatches(instanceIDPattern,
					"must be inst- and 32 lower-case hex digits, as the instances data source reports it")},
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
	documentActionSchema(&resp.Schema)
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
	if data.InstanceID.IsNull() || data.InstanceID.IsUnknown() || data.Action.IsNull() || data.Action.IsUnknown() {
		return
	}
	target, ok := knownTarget(a.meta, data.Region, data.Project)
	if !ok {
		return // the invoke reports it
	}
	id := data.InstanceID.ValueString()
	got, err := a.meta.Client.GetInstanceWithResponse(ctx, target.region, target.project, id, nil)
	if err != nil || got.JSON200 == nil {
		return
	}
	resp.Diagnostics.AddWarning(
		redactDiagnosticText(fmt.Sprintf("Invoking this sends %s to instance %s", data.Action.ValueString(), id)),
		redactDiagnosticText(fmt.Sprintf("Instance `%s` is `%s` on host `%s` as of this plan. The invoke "+
			"sends `%s` to the machine and doesn't wait for it to get there: the platform doesn't report "+
			"when it has.", id, enumOrNull(got.JSON200.State).ValueString(), deref(got.JSON200.Hostname),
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
		id: data.InstanceID.ValueString(), action: data.Action.ValueString(),
		send: resp.SendProgress, diags: &resp.Diagnostics,
	}
	run.power(ctx)
}

type powerRun struct {
	meta   *Meta
	target clusterTarget
	id     string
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

func (p powerRun) power(ctx context.Context) {
	p.say(ctx, "Sending %s to instance %s.", p.action, p.id)
	got, err := p.meta.Client.ExecuteInstancePowerActionWithResponse(ctx, p.target.region, p.target.project, p.id, p.action)
	switch {
	case err != nil:
		addAdvisedError(p.diags, powerFailed, p.mayHaveLanded(), err)
		return
	case got.JSON202 != nil:
		state := "an unreported state"
		if got.JSON202.State != nil {
			state = "`" + string(*got.JSON202.State) + "`"
		}
		p.say(ctx, "The platform accepted %s for instance %s, which was %s when it was submitted. "+
			"The platform doesn't report when the machine gets there.", p.action, p.id, state)
		return
	}

	refusal := k0rdent.CheckResponse(got.HTTPResponse, got.Body)
	if refusal == nil {
		refusal = answeredWithout(got.HTTPResponse, "instance")
	}
	addAdvisedError(p.diags, powerFailed, p.refusalAdvice(got.HTTPResponse, got.Body), refusal)
}

func (p powerRun) refusalAdvice(resp *http.Response, body []byte) string {
	apiErr := apiErrorOf(resp, body)
	status := 0
	if resp != nil {
		status = resp.StatusCode
	}
	has := func(reason string) bool { return apiErr != nil && apiErr.HasReason(reason) }
	switch {
	case status >= 500:
		return p.mayHaveLanded()
	case has(powerActionInFlight):
		wait := "the platform's guard interval"
		if s, ok := retryAfterSeconds(resp, apiErr); ok {
			wait = fmt.Sprintf("about %d seconds", s)
		}
		return fmt.Sprintf("Another power action on this instance's machine was accepted a short while ago, "+
			"and the platform takes no other until its guard interval passes. `%s` wasn't sent. Invoke the "+
			"action again in %s if it's still wanted: the provider doesn't send it again on its own, since a "+
			"power action sent twice isn't the same as once.", p.action, wait)
	case has(reservationDrifted):
		return fmt.Sprintf("The platform can't confirm that the machine instance `%s` records is still its "+
			"own, so it refused rather than act on a machine that might not be. Nothing was sent. Read the "+
			"instance's `state` and `state_message`. If they don't explain it, it's for whoever runs the "+
			"platform.", p.id)
	case has(powerTargetUnidentified):
		return "The platform doesn't know this machine's hardware identity yet, so it has nothing to send " +
			"the action to. Nothing was sent. Invoke the action again later."
	case has(powerActionUnsupported):
		return "The machine this instance occupies has no power control, and that won't change for this " +
			"machine. Nothing was sent, and invoking again won't help."
	case has(powerTargetUnreachable):
		return fmt.Sprintf("Instance `%s` exists, but the platform no longer knows the machine it records. "+
			"Nothing was sent. Read the instance's `state` and `state_message`.", p.id)
	case status == http.StatusGone:
		return fmt.Sprintf("Instance `%s` was deleted, so there's no machine to act on, and nothing was sent. "+
			"Remove the action or point `instance_id` at an instance that exists.", p.id)
	case status == http.StatusNotFound:
		return fmt.Sprintf("There's no instance `%s` in project `%s`, region `%s`, so nothing was sent. Check "+
			"`instance_id`, and `region` and `project` or the provider's.", p.id, p.target.project, p.target.region)
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return "The platform refused the credential. Nothing was sent. A power action needs a role that may " +
			"change instances in this project."
	}
	return ""
}

func (p powerRun) mayHaveLanded() string {
	return fmt.Sprintf("`%s` may have reached the platform before the request failed, so it may or may not "+
		"have run. The platform can refuse another power action on this machine for up to its guard "+
		"interval even if this one never ran. Before invoking again, read the instance's "+
		"`last_power_action_error` and check the host itself.", p.action)
}

func retryAfterSeconds(resp *http.Response, apiErr *k0rdent.APIError) (int, bool) {
	if resp != nil {
		if n, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && n >= 0 {
			return n, true
		}
	}
	if apiErr == nil {
		return 0, false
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
