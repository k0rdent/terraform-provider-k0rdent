package provider

import (
	"cmp"
	"context"
	"fmt"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

const (
	failedWaits = "wait"
	failedKept  = "keep"
)

func onFailedSchemaAttribute() schema.StringAttribute {
	return schema.StringAttribute{
		Optional:   true,
		Validators: []validator.String{stringvalidator.OneOf(failedWaits, failedKept)},
		MarkdownDescription: "What a plan does with a cluster the platform reports `failed`. `wait` is the default. " +
			"A kept create can plan replacement only when its original execution failed without cancellation. " +
			"Replacement requires the same UID, execution, operation completion time, and `failed` state on the next check. " +
			"Otherwise `wait` plans an update and warns with the platform's reason. Apply waits up to " + shortDuration(DefaultProvisionalFailureWindow) +
			" for the cluster to return to `active`. It fails without deleting the cluster if recovery takes longer. " +
			"The window starts when the operation that failed the cluster completes, using the platform's clock. " +
			"For pending evidence of a kept create, apply waits through that window and can record the failure. Once recorded, the next normal plan can propose replacement immediately if the evidence still matches. " +
			"Missing execution ID or completion time means ordinary recovery. If `timeouts.create` ends first, nothing is deleted. Use `keep` to retain a failed cluster. The plan warns and proposes no recovery change. The platform doesn't scale or upgrade a `failed` cluster. " +
			"You can still change `tags`, `display_name` and `description`. With either value, changing the ClusterType version fails before apply changes the cluster. " +
			"Set `cluster_type` back to the version in `cluster_type_resolved`. The plan only warns, so `terraform destroy` still works. " +
			"A different execution or completion time, or missing evidence, prevents replacement. An adopt-only plan doesn't replace a failed create. " +
			"A cluster left `failed` by cancellation, including the `" + ResourceName(clusterCancelOperationActionSuffix) + "` action or a cancelled create, needs no recovery either way. A legacy pending receipt can still require an additional apply to PATCH the receipt on an active, failed or cancelled cluster. Rotation waits while updating.\n\nNever sent to the platform.",
	}
}

// failedReadKey keeps the name v0.1.0 wrote.
var failedReadKey = privateKey[failedRead]{"failed_read", "the failed cluster's reason"}

func recordFailed(ctx context.Context, private privateWriter, state string, f failedRead) diag.Diagnostics {
	if state == failedState {
		return failedReadKey.set(ctx, private, f)
	}
	return failedReadKey.clear(ctx, private)
}

func lastFailed(ctx context.Context, private privateState) failedRead {
	f, _ := failedReadKey.get(ctx, private)
	return f
}

func waitsOnFailed(onFailed types.String, f failedRead) bool {
	return onFailed.ValueString() != failedKept && f.waits()
}

// advisesKeep reports whether `on_failed = "keep"` helps. It would turn the
// repair of a failed group change off.
func advisesKeep(ctx context.Context, private privateState, onFailed types.String) bool {
	_, groups := clusterGroupsExecutionKey.get(ctx, private)
	return !groups && waitsOnFailed(onFailed, lastFailed(ctx, private))
}

func planClusterWait(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, state string) {
	keep, _ := resumeTagFields(ctx, req, resp, nameDisplayName, nameDescription, "tags")
	planWaitOn(ctx, req, resp, state, keep...)
}

func (r *clusterResource) planClusterRecovery(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, uid string, record createRecord) {
	prior := priorState(ctx, req.State)
	if createUnsettled(ctx, req.Private) {
		switch prior {
		case stateDeleting:
			planCreateTeardown(ctx, req, resp)
			return
		case failedState:
		default:
			planClusterWait(ctx, req, resp, prior)
			return
		}
	}
	switch prior {
	case creatingState:
		planClusterWait(ctx, req, resp, creatingState)
		return
	case "":
		var state clusterModel
		resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
		if !resp.Diagnostics.HasError() && unconfirmedClusterCreate(state, uid) {
			planClusterWait(ctx, req, resp, "")
		}
		return
	case failedState:
	default:
		return
	}
	window := DefaultProvisionalFailureWindow
	if r.meta != nil {
		window = r.meta.Wait.ProvisionalFailureWindow
	}
	wait := min(window, r.failedRecoveryLimit(ctx, resp, record))
	var id, onFailed types.String
	resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root("id"), &id)...)
	resp.Diagnostics.Append(resp.Plan.GetAttribute(ctx, path.Root(onFailedAttribute), &onFailed)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if r.planGroupsRepair(ctx, req, resp, id.ValueString(), onFailed) {
		return
	}
	failure := lastFailed(ctx, req.Private)
	event, remoteDetail := r.plannedCreatePoll(ctx, req, record, onFailed, failure)
	if event.now.confirmsCreate(record.UID, record.Execution) {
		resp.Diagnostics.Append(record.saveSuccess(ctx, resp.Private)...)
	}
	var onCreateTimeout types.String
	resp.Diagnostics.Append(resp.Plan.GetAttribute(ctx, path.Root(onCreateTimeoutAttribute), &onCreateTimeout)...)
	policy := failedCreatePlanPolicy{onFailed: onFailed, onCreateTimeout: onCreateTimeout, window: window, wait: wait}
	v := policy.planCreateVerdict(id.ValueString(), remoteDetail, failure, event, record)
	resp.Diagnostics.Append(v.diagnostics...)
	if v.replace {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, failedCreateReplacementPath, types.StringUnknown())...)
		resp.RequiresReplace = append(resp.RequiresReplace, failedCreateReplacementPath)
	} else if v.resume {
		planClusterWait(ctx, req, resp, failedState)
	}
}

func (r *clusterResource) plannedCreatePoll(ctx context.Context, req resource.ModifyPlanRequest, record createRecord, onFailed types.String, failure failedRead) (heldCreatePoll, string) {
	event := heldCreatePoll{tokenMatched: true}
	if onFailed.ValueString() == failedKept ||
		(!record.failed() || onFailed.IsUnknown()) && (!record.pending() || !failure.waits()) {
		return event, ""
	}
	target, id, ok := plannedTarget(ctx, r.meta, tfsdk.Plan(req.State))
	if !ok {
		return event, ""
	}
	a := readPlannedCluster(ctx, heldCluster{r.meta.Client, target, id, record.UID})
	if a.kind != clusterSame {
		return event, ""
	}
	event.now = a.snapshot()
	return event, clusterReadStates.detail(*a.cluster)
}

type failedCreatePlanPolicy struct {
	onFailed, onCreateTimeout types.String
	window                    time.Duration
	wait                      time.Duration // The window, cut short by the resource's own timeouts.
}

// failedRecoveryLimit is the timeout that stops an apply's wait for a failed
// cluster. Finishing a create runs under timeouts.create alone. Any other wait
// is also part of an update.
func (r *clusterResource) failedRecoveryLimit(ctx context.Context, resp *resource.ModifyPlanResponse, record createRecord) time.Duration {
	var limits timeouts.Value
	resp.Diagnostics.Append(resp.Plan.GetAttribute(ctx, path.Root(nameTimeouts), &limits)...)
	var cfg waitConfig
	if r.meta != nil {
		cfg = r.meta.Wait
	}
	create := configuredTimeout(ctx, limits.Create, cmp.Or(clusterStates.timeout(cfg), DefaultLongOperationTimeout), &resp.Diagnostics)
	if record.pending() {
		return create
	}
	return min(create, configuredTimeout(ctx, limits.Update, cmp.Or(cfg.Timeout, DefaultOperationTimeout), &resp.Diagnostics))
}

func (policy failedCreatePlanPolicy) planCreateVerdict(id, remoteDetail string, failure failedRead, event heldCreatePoll, record createRecord) (v createVerdict) {
	advanced := advance(createEvidence(record), event)
	createFailed := waitsOnFailed(policy.onFailed, failure) && ownCreateFailure(record, event.now, false)
	kept := policy.onFailed.ValueString() == failedKept
	if !kept && !policy.onFailed.IsUnknown() && advanced.record.matches(event.now) {
		v.replace = true
		v.diagnostics.AddWarning(fmt.Sprintf("The plan replaces cluster %q after its create failed", id),
			redactDiagnosticText(fmt.Sprintf("The platform still reports the cluster `failed`%s. A destroy-first replacement deletes UID %s if deletion succeeds. Check the order before applying. A create-before-destroy attempt can claim or refuse the cluster first.", remoteDetail, advanced.record.UID)))
		return v
	}
	v.resume = waitsOnFailed(policy.onFailed, failure)
	summary := fmt.Sprintf("Cluster %q is failed", id)
	limits := "The platform doesn't scale or upgrade a `failed` cluster, though its `tags`, " +
		"`display_name` and `description` can still change."
	var what string
	switch {
	case !failure.waits():
		summary += " after a cancel"
		what = "That's what cancelling its operation leaves, so no recovery is planned. A pending receipt can still require an in-place update. " + limits
	case kept:
		what = "`on_failed` is `keep`, so no recovery is planned. A pending receipt can still require an in-place update. " + limits
	case createFailed:
		what = fmt.Sprintf("The create operation failed. The platform can still bring it back to `active`. The plan updates it. `terraform apply` waits until it recovers or stays `failed` for %s after its operation completed. "+
			"If it stays `failed` that long, apply records the failure without deleting the cluster. "+
			"The next normal plan can replace it if the failure policy allows replacement. "+
			"The original non-cancelled execution, UID, completion time and failed state must still match. "+
			"If the create timeout ends first, nothing is deleted and the next plan tries again.", shortDuration(policy.window))
	default:
		what = fmt.Sprintf("The provider couldn't confirm that the original create operation failed. The platform can still bring it back to `active`. The plan updates it. `terraform apply` waits up to %s for it to recover. If it doesn't, the apply fails and nothing is deleted.", shortDuration(policy.wait))
	}
	detail := fmt.Sprintf("The platform reports the cluster `failed`%s. %s", failure.Detail, what)
	if !createFailed && v.resume {
		detail += " " + failedAdvice(advanced.record.recoversUnattended(policy.onCreateTimeout))
	}
	if v.resume {
		detail += " To skip recovery, set `on_failed = \"keep\"`."
	}
	v.diagnostics.AddWarning(summary, redactDiagnosticText(detail))
	return v
}

func failedAdvice(keepsCreates bool) string {
	if keepsCreates {
		return "The provider plans no replacement without proof that this cluster's own create failed. Plan and apply the same configuration to wait again, or run `terraform destroy`."
	}
	return replaceAdvice(nameCluster, ResourceName(clusterResourceSuffix))
}

func clusterWaitsOutFailed(on bool) func(context.Context, string, privateState) bool {
	if !on {
		return nil
	}
	return func(ctx context.Context, was string, private privateState) bool {
		return was == failedState && lastFailed(ctx, private).waits()
	}
}

// repairsGroups reports a failed cluster whose groups the plan sends again.
// `on_failed = "keep"` plans no recovery, and a cancelled change stays cancelled.
func repairsGroups(ctx context.Context, private privateState, state, onFailed types.String) bool {
	execution, _ := clusterGroupsExecutionKey.get(ctx, private)
	return execution != "" && state.ValueString() == failedState && onFailed.ValueString() != failedKept && lastFailed(ctx, private).waits()
}

func (r *clusterResource) planGroupsRepair(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, id string, onFailed types.String) bool {
	if execution, _ := clusterGroupsExecutionKey.get(ctx, req.Private); execution == "" || onFailed.ValueString() == failedKept {
		return false
	}
	var configured, held types.List
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root(nameSecurityGroups), &configured)...)
	resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root(nameSecurityGroups), &held)...)
	if resp.Diagnostics.HasError() {
		return true
	}
	if !lastFailed(ctx, req.Private).waits() {
		if configured.IsNull() || configured.Equal(held) {
			warnGroupsCancelled(&resp.Diagnostics, id)
		}
		return true
	}
	warnGroupsRepair(&resp.Diagnostics, id, held, configured)
	planClusterWait(ctx, req, resp, failedState)
	return true
}
