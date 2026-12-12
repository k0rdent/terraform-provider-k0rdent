package provider

import (
	"context"
	"fmt"
	"net/http"
	"time"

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

const (
	msgCancelOperationFailed = "Could not cancel the cluster's operation"
	msgClusterState          = "Cluster %s is %s."
)

var (
	_ action.Action               = (*clusterCancelOperationAction)(nil)
	_ action.ActionWithConfigure  = (*clusterCancelOperationAction)(nil)
	_ action.ActionWithModifyPlan = (*clusterCancelOperationAction)(nil)
)

func newClusterCancelOperationAction() action.Action {
	return &clusterCancelOperationAction{}
}

type clusterCancelOperationAction struct{ meta *Meta }

type clusterCancelOperationModel struct {
	Region      types.String   `tfsdk:"region"`
	Project     types.String   `tfsdk:"project"`
	ClusterID   types.String   `tfsdk:"cluster_id"`
	ExecutionID types.String   `tfsdk:"execution_id"`
	Timeouts    timeouts.Value `tfsdk:"timeouts"`
}

func (a *clusterCancelOperationAction) Metadata(_ context.Context, _ action.MetadataRequest, resp *action.MetadataResponse) {
	resp.TypeName = ResourceName(clusterCancelOperationActionSuffix)
}

func (a *clusterCancelOperationAction) Schema(ctx context.Context, _ action.SchemaRequest, resp *action.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Cancels the operation a cluster is running: a create, a scale or an upgrade " +
			"that is still `creating` or `updating`. The cluster stays. Invoke it by name with " +
			"`terraform apply -invoke=action." + ResourceName(clusterCancelOperationActionSuffix) +
			".<name>`, or bind it to a resource with `action_trigger`. Actions need Terraform 1.14 or " +
			"later, and nothing else in this provider needs it.\n\n" +
			"It stops a create, scale or upgrade that's still running and keeps the cluster. Without it, " +
			"the only way to stop one is `terraform destroy`, which deletes the cluster. A realistic use " +
			"is a scale-up stuck waiting on hosts that won't come (like a dead BMC), when you want the " +
			"existing cluster to stay.\n\n" +
			"A wait that times out leaves the operation running. The destroys that cancel it are " +
			"`terraform destroy` and the destroy that starts an apply replacing the cluster, a tainted " +
			"one included, unless `on_destroy_busy` is `wait`.\n\n" +
			"It reads the cluster and cancels the operation running then, by the `operation.executionId` " +
			"the platform reports, or only the one `execution_id` names. The platform settles a cancelled " +
			"create or upgrade `failed`, with `operation.status` `cancelled`. From API v1.3.1, a scale it " +
			"stopped before it changed the cluster settles `active` instead, with the old node counts and " +
			"`operation.status` `cancelled`, and one it can't confirm that for settles `failed`. The action " +
			"waits for the cluster to settle and reports each state it reads as progress. Whatever the " +
			"operation was doing doesn't finish. " +
			"An accepted cancel can still lose the race: when the operation finishes or fails first, the " +
			"action says so, with a warning that nothing was cancelled.\n\n" +
			"The platform has no call to retry or resume a cancelled operation, and it neither scales nor " +
			"upgrades a `failed` cluster. Its `tags`, `display_name` and `description` can still change. " +
			"After a cancelled create, the platform tears down what it built, " +
			"unless the cancel came after the cluster was ready. Terraform has the cluster tainted, so the " +
			"next apply replaces it. After a cancelled scale that settles `active`, the cluster has its old " +
			"node counts: the next plan asks for the scale again, and its apply runs it. After one that " +
			"settles `failed`, the platform records the old node count, though some new nodes may already " +
			"be in the cluster. The next plan asks for the scale again, and its apply fails. To plan " +
			"clean, set `node_count` to the count the plan shows the cluster has. After a cancelled upgrade, the platform records the old version, though the cluster may " +
			"already run the new one. A plan whose `cluster_type` names the new version fails, and so does " +
			"`terraform destroy`, which plans first. To plan clean, set `cluster_type` to the version the " +
			"error names.\n\n" +
			"A plan that invokes it reads the cluster and warns what it will cancel. Left unpinned, the " +
			"invoke cancels whatever is running when it runs, which can be an operation that started after " +
			"the plan. Set `execution_id` to cancel only the one the plan read.\n\n" +
			"A cluster with nothing in flight succeeds with a warning that nothing was cancelled, as does " +
			"an operation that finishes or was cancelled before the request arrives: no operation " +
			"running is the outcome the action is for, so running it twice is safe. It fails, and " +
			"cancels nothing, when the cluster doesn't exist, when it's being deleted (a delete has no " +
			"cancel), when the operation running isn't the one `execution_id` names, when the cluster " +
			"began another operation before the cancel arrived, and when the platform refuses the " +
			"cancel. It never cancels an operation it didn't read or wasn't asked about. Run it again " +
			"to cancel that one.",
		Attributes: map[string]schema.Attribute{
			nameClusterID: schema.StringAttribute{
				Required: true,
				MarkdownDescription: "The cluster whose operation to cancel, such as a `" +
					ResourceName(clusterResourceSuffix) + "` resource's `id`.",
				Validators: []validator.String{urlSafeIdentifier},
			},
			nameRegion: schema.StringAttribute{
				Optional:            true,
				MarkdownDescription: descClusterRegion,
				Validators:          []validator.String{urlSafeIdentifier},
			},
			nameProject: schema.StringAttribute{
				Optional:            true,
				MarkdownDescription: descClusterProject,
				Validators:          []validator.String{urlSafeIdentifier},
			},
			nameExecutionID: schema.StringAttribute{
				Optional: true,
				MarkdownDescription: "The operation to cancel, as the cluster's `operation.executionId` " +
					"names it. When set, the action cancels this operation only, and refuses when the " +
					"cluster is running another. Left out, it cancels whatever the cluster is running " +
					"when the action reads it.",
				// "" would cancel whatever is running, not the operation the configuration meant to pin.
				Validators: []validator.String{stringvalidator.LengthAtLeast(1)},
			},
		},
		Blocks: map[string]schema.Block{
			nameTimeouts: timeouts.Block(ctx),
		},
	}
	documentActionSchema(&resp.Schema)
}

func (a *clusterCancelOperationAction) Configure(_ context.Context, req action.ConfigureRequest, resp *action.ConfigureResponse) {
	a.meta = configureMeta(req.ProviderData, &resp.Diagnostics)
}

func (a *clusterCancelOperationAction) ModifyPlan(ctx context.Context, req action.ModifyPlanRequest, resp *action.ModifyPlanResponse) {
	if a.meta == nil {
		return
	}
	var data clusterCancelOperationModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if data.ClusterID.IsNull() || data.ClusterID.IsUnknown() || data.ExecutionID.IsUnknown() {
		return
	}
	target, ok := knownTarget(a.meta, data.Region, data.Project)
	if !ok {
		return // the invoke reports it
	}
	id := data.ClusterID.ValueString()
	now, err := readClusterNow(ctx, a.meta.Client, target, id)
	if err != nil || !now.found || cancelStepFor(now, data.ExecutionID.ValueString()) != cancelSends {
		return
	}
	after := cancelledSettles + " An operation that finishes before the invoke runs leaves nothing to cancel, " +
		"and the invoke says so."
	if data.ExecutionID.IsNull() {
		resp.Diagnostics.AddWarning(
			redactDiagnosticText(fmt.Sprintf("Invoking this cancels whatever cluster %s is running, now %s", id, now.execution)),
			redactDiagnosticText(fmt.Sprintf("The cluster is `%s` as of this plan, running `%s`. With no "+
				"`execution_id`, the invoke cancels whatever the cluster is running when it runs, which "+
				"may be an operation that started after this plan rather than `%s`. To cancel only that one, "+
				"set `execution_id = %q`. Whatever the cancelled operation was doing won't finish. %s",
				now.state, now.execution, now.execution, now.execution, after)))
		return
	}
	resp.Diagnostics.AddWarning(
		redactDiagnosticText(fmt.Sprintf("Invoking this cancels operation %s on cluster %s", now.execution, id)),
		redactDiagnosticText(fmt.Sprintf("The cluster is `%s` as of this plan, running `%s`. The invoke cancels "+
			"that operation and no other, and waits for the cluster to settle. Whatever the operation was "+
			"doing won't finish. %s", now.state, now.execution, after)))
}

const cancelledSettles = "A cancelled create or upgrade leaves the cluster `failed`, which the platform neither " +
	"scales nor upgrades, and so does a scale it can't confirm it stopped before it changed the cluster. From " +
	"API v1.3.1, a scale it stopped in time leaves the cluster `active` with its old node counts."

func (a *clusterCancelOperationAction) Invoke(ctx context.Context, req action.InvokeRequest, resp *action.InvokeResponse) {
	var data clusterCancelOperationModel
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
	wait := a.meta.Wait
	wait.Raise = "the action's `timeouts.invoke`, or `operation_timeout` in the provider block"
	run := cancelRun{
		client: a.meta.Client, wait: wait, target: target,
		id: data.ClusterID.ValueString(), want: data.ExecutionID.ValueString(),
		send: resp.SendProgress, diags: &resp.Diagnostics,
	}
	run.cancel(ctx)
}

type cancelRun struct {
	client *k0rdent.ClientWithResponses
	wait   waitConfig
	target clusterTarget
	id     string
	want   string
	send   func(action.InvokeProgressEvent)
	diags  *diag.Diagnostics
}

func (c cancelRun) say(ctx context.Context, format string, args ...any) {
	msg := redactDiagnosticText(fmt.Sprintf(format, args...))
	tflog.Info(ctx, msg, map[string]any{nameCluster: c.id})
	if c.send != nil {
		c.send(action.InvokeProgressEvent{Message: msg})
	}
}

func (c cancelRun) nothingToCancel(ctx context.Context, detail string) {
	c.say(ctx, "Nothing to cancel on cluster %s.", c.id)
	c.diags.AddWarning(redactDiagnosticText("Nothing to cancel on cluster "+c.id), redactDiagnosticText(detail))
}

func (c cancelRun) fail(detail string) {
	c.diags.AddError(msgCancelOperationFailed, redactDiagnosticText(detail))
}

func (c cancelRun) cancel(ctx context.Context) {
	now, err := readClusterNow(ctx, c.client, c.target, c.id)
	if err != nil {
		addWaitError(c.diags, "Could not read the cluster to cancel its operation", err)
		return
	}
	if !now.found {
		c.fail(fmt.Sprintf("The platform answered 404 for cluster `%s` in project `%s`, region `%s`, so there "+
			"is no operation to cancel. Check `cluster_id`, and `region` and `project` or the provider's.",
			c.id, c.target.project, c.target.region))
		return
	}
	if now.execution != "" {
		c.say(ctx, "Cluster %s is %s, and its operation %s reads %s.", c.id, now.state, now.execution, now.status)
	} else {
		c.say(ctx, msgClusterState, c.id, now.state)
	}
	if !c.decide(ctx, now, c.want) {
		return
	}

	c.say(ctx, "Cancelling operation %s.", now.execution)
	got, err := c.client.CancelClusterWithResponse(ctx, c.target.region, c.target.project, c.id,
		k0rdent.CancelClusterJSONRequestBody{ExecutionId: now.execution})
	if err != nil {
		addAdvisedError(c.diags, msgCancelOperationFailed, c.mayHaveLanded(now), err)
		return
	}
	reply := classifyClusterCancel(got)
	switch reply {
	case clusterCancelAccepted:
		c.settle(ctx, now)
		return
	case clusterCancelGone:
		c.nothingToCancel(ctx, fmt.Sprintf("Cluster `%s` was deleted before the cancel arrived, so the "+
			"platform answered 404 and there's no operation left to cancel.", c.id))
		return
	}
	advice := c.refusalAdvice(now, got.HTTPResponse)
	if reply == clusterCancelConflict {
		again, readErr := readClusterNow(ctx, c.client, c.target, c.id)
		step := cancelStepFor(again, now.execution)
		switch {
		case readErr != nil:
		case !again.found:
			c.nothingToCancel(ctx, fmt.Sprintf("Cluster `%s` was deleted before the cancel arrived, so "+
				"there's no operation left to cancel.", c.id))
			return
		case step == cancelNothingRunning:
			c.nothingToCancel(ctx, fmt.Sprintf("Operation `%s` finished before the cancel arrived: the "+
				"platform refused the cancel with 409, and cluster `%s` now reads `%s` with nothing in flight. "+
				"Nothing was cancelled.", now.execution, c.id, again.state))
			return
		case step == cancelAlreadyCancelled:
			c.nothingToCancel(ctx, fmt.Sprintf("Operation `%s` was already cancelled when this cancel arrived, "+
				"and cluster `%s` reads `%s`.", now.execution, c.id, again.state))
			return
		case step == cancelOtherOperation:
			advice = fmt.Sprintf("The cancel named `%s`, and cluster `%s` began another operation, `%s`, before "+
				"it arrived. The platform cancels only the operation a request names, and this action cancels "+
				"only the one it read, so `%s` is still running. Nothing was cancelled. To cancel `%s` too, "+
				"invoke the action again.", now.execution, c.id, again.execution, again.execution, again.execution)
		}
	}
	addAdvisedError(c.diags, msgCancelOperationFailed, advice, clusterCancelError(got))
}

func (c cancelRun) refusalAdvice(now clusterNow, resp *http.Response) string {
	was := fmt.Sprintf("The cluster was `%s`, running `%s`. ", now.state, now.execution)
	status := 0
	if resp != nil {
		status = resp.StatusCode
	}
	switch {
	case status >= 500:
		return c.mayHaveLanded(now)
	case status == http.StatusBadRequest:
		return was + "The platform refused the cancel as malformed. Nothing was cancelled. The request is the " +
			"provider's, not the configuration's, so invoking again won't help."
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return was + "The platform refused the credential. Nothing was cancelled. Cancelling needs a role " +
			"that may change clusters in this project."
	case status == http.StatusConflict:
		return was + "The platform refused the cancel for the cluster's state. Nothing was cancelled. " +
			"Read the cluster before invoking the action again."
	}
	return was + "The platform refused the cancel. Nothing was cancelled."
}

func (c cancelRun) mayHaveLanded(now clusterNow) string {
	return fmt.Sprintf("The cluster was `%s`, running `%s`. The cancel may have landed before the request "+
		"failed. Read the cluster before invoking the action again: `operation.status` `cancelled` means it "+
		"did, whether the cluster reads `failed` or, after a scale, `active`. Invoking again is safe either way, since an operation already cancelled "+
		"ends in a warning, not another cancel.", now.state, now.execution)
}

func (c cancelRun) decide(ctx context.Context, now clusterNow, want string) bool {
	switch cancelStepFor(now, want) {
	case cancelSends:
		return true
	case cancelNothingRunning:
		named := ""
		if want != "" {
			named = fmt.Sprintf(" Operation `%s` isn't running.", want)
		}
		c.nothingToCancel(ctx, fmt.Sprintf("Cluster `%s` is `%s` and has no operation in flight, so there was "+
			"nothing to cancel and no cancel was sent.%s", c.id, now.state, named))
	case cancelAlreadyCancelled:
		c.nothingToCancel(ctx, fmt.Sprintf("Operation `%s` on cluster `%s` was already cancelled: the cluster "+
			"is `%s` and its operation reads `cancelled`. No cancel was sent.", now.execution, c.id, now.state))
	case cancelOtherOperation:
		c.fail(fmt.Sprintf("Cluster `%s` is `%s`, running operation `%s`, and this action was asked to cancel "+
			"`%s`. It cancels only the operation it's asked about, so `%s` is still running. Nothing was "+
			"cancelled. To cancel `%s`, set `execution_id` to it, or leave `execution_id` out.",
			c.id, now.state, now.execution, want, now.execution, now.execution))
	case cancelNoExecution:
		c.fail(fmt.Sprintf("Cluster `%s` is `%s`, and the platform cancels an operation only by the id in the "+
			"cluster's `operation.executionId`. The cluster names none, so nothing was cancelled. Once it "+
			"names its operation, invoking the action again cancels it.", c.id, now.state))
	case cancelDeleting:
		c.fail(fmt.Sprintf("Cluster `%s` is `%s`. A delete has no cancel on the platform, so nothing was "+
			"cancelled.", c.id, now.state))
	default:
		addWaitError(c.diags, msgCancelOperationFailed, unknownStateError(nameCluster, string(now.state)))
	}
	return false
}

func (c cancelRun) settle(ctx context.Context, was clusterNow) {
	c.say(ctx, "The platform accepted the cancel of %s.", was.execution)
	var last k0rdent.ClusterState
	var lastSaid time.Time
	read := func(ctx context.Context) (clusterNow, error) {
		return readClusterNow(ctx, c.client, c.target, c.id)
	}
	final, err := waitForClusterOperation(ctx, c.wait, "the cluster whose operation was cancelled", read, func(after clusterNow) {
		if after.state != last || time.Since(lastSaid) >= cancelProgressEvery {
			c.say(ctx, msgClusterState, c.id, after.state)
			last, lastSaid = after.state, time.Now()
		}
	})
	if err != nil {
		addAdvisedError(c.diags, "The cluster did not settle after its operation was cancelled",
			fmt.Sprintf("The platform accepted the cancel of `%s`, and that isn't undone. The cluster hadn't "+
				"settled when the action stopped waiting. Read it again before invoking the action again.",
				was.execution), err)
		return
	}
	switch {
	case !final.found:
		c.say(ctx, "Cluster %s is gone, so how the cancel of %s ended can't be read.", c.id, was.execution)
		c.diags.AddWarning(redactDiagnosticText("Can't tell whether the cancel of "+was.execution+" stopped it"),
			redactDiagnosticText(fmt.Sprintf("The platform accepted the cancel of `%s`. %s", was.execution,
				unknownCancelEnd(final))))
	case final.state == k0rdent.ClusterStateDeleting || final.state == k0rdent.ClusterStateDeleted:
		ending := "The cluster now reports the delete, so how the cancel ended can't be read from it."
		if cancelEndOf(was, final) == cancelEndCancelled {
			ending = "The operation reads `cancelled`: whatever it was doing did not finish."
			c.say(ctx, "Cancelled operation %s. Cluster %s is now being deleted.", was.execution, c.id)
		} else {
			c.say(ctx, "Cluster %s is now being deleted, so how the cancel of %s ended can't be read.", c.id, was.execution)
		}
		c.diags.AddWarning(redactDiagnosticText("Cluster "+c.id+" is being deleted"),
			redactDiagnosticText(fmt.Sprintf("The platform accepted the cancel of `%s`, and cluster `%s` then "+
				"read `%s`: a delete started after the cancel. %s A delete has no cancel, so the action leaves "+
				"it running.", was.execution, c.id, last, ending)))
	default:
		c.ended(ctx, was, final)
	}
}

func (c cancelRun) ended(ctx context.Context, was, after clusterNow) {
	switch cancelEndOf(was, after) {
	case cancelEndCancelled:
		c.say(ctx, "Cancelled operation %s. Cluster %s is %s, with nothing in flight.", was.execution, c.id, after.state)
	case cancelEndFinished:
		c.say(ctx, "Operation %s finished before the cancel took effect. Cluster %s is %s.", was.execution, c.id, after.state)
		c.diags.AddWarning(redactDiagnosticText("Operation "+was.execution+" finished before the cancel took effect"),
			redactDiagnosticText(fmt.Sprintf("The platform accepted the cancel of `%s`, but the operation reads "+
				"`succeeded` and cluster `%s` is `%s`: what it was doing landed. Nothing was cancelled.",
				was.execution, c.id, after.state)))
	case cancelEndFailed:
		c.say(ctx, "Operation %s failed before the cancel took effect. Cluster %s is %s.", was.execution, c.id, after.state)
		c.diags.AddWarning(redactDiagnosticText("Operation "+was.execution+" failed before the cancel took effect"),
			redactDiagnosticText(fmt.Sprintf("The platform accepted the cancel of `%s`, but the operation reads "+
				"`failed` and cluster `%s` is `%s`: it failed on its own first. Nothing was cancelled. The "+
				"cluster's `stateReason` on the platform says why.", was.execution, c.id, after.state)))
	default:
		c.say(ctx, msgClusterState, c.id, after.state)
		c.diags.AddWarning(redactDiagnosticText("Can't tell whether the cancel of "+was.execution+" stopped it"),
			redactDiagnosticText("The platform accepted the cancel of `"+was.execution+"`. "+unknownCancelEnd(after)))
	}
}

const cancelProgressEvery = 30 * time.Second
