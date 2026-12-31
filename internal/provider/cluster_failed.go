package provider

import (
	"cmp"
	"context"
	"fmt"
	"strings"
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

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

func onFailedSchemaAttribute() schema.StringAttribute {
	return schema.StringAttribute{
		Optional:   true,
		Validators: []validator.String{stringvalidator.OneOf(failedWaits, failedKept)},
		MarkdownDescription: "What a plan does with a cluster the platform reports `failed`. `wait` is the default. " +
			"If the create is what failed or was cancelled, the next plan after the failure window proposes a replacement. A cancelled create has no window. " +
			"The proof is the create's execution in state, or the stages of the cluster's last operation. " +
			"Replacement requires the same UID, execution, operation completion time, and `failed` state on the next check. " +
			"Without proof, `wait` plans an update and warns with the platform's reason. Apply waits up to " + shortDuration(DefaultProvisionalFailureWindow) +
			" for the cluster to return to `active`. It fails without deleting the cluster if recovery takes longer. " +
			"The window starts when the operation that failed the cluster completes, using the platform's clock. " +
			"An apply that runs while the window is open waits for its end, and then fails if the cluster hasn't recovered. " +
			"Missing execution ID or completion time means ordinary recovery. If `timeouts.create` ends first, nothing is deleted. Use `keep` to retain a failed cluster. The plan warns and proposes no recovery change. If Terraform tainted the cluster, set `keep` first and then run " + shellCommands("terraform untaint '<address>'", ".") + " With `wait`, the next plan can replace the cluster also after the untaint. The platform doesn't scale or upgrade a `failed` cluster. " +
			"You can still change `tags`, `display_name` and `description`. With either value, changing the ClusterType version fails before apply changes the cluster. The one exception is a `security_groups` change that failed and that the plan sends again: the upgrade follows once the cluster is `active`. " +
			"Set `cluster_type` back to the version in `cluster_type_resolved`. The plan only warns, so `terraform destroy` still works. " +
			"A different execution or completion time, or missing evidence, prevents replacement. An adopt-only plan doesn't replace a failed create. " +
			"A cluster left `failed` by a cancelled change, including by the `" + ResourceName(clusterCancelOperationActionSuffix) + "` action, needs no recovery either way.\n\nNever sent to the platform.",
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
	case stateDeleting:
		if record.failed() {
			r.planVerdict(ctx, req, resp, createVerdict{replace: true}, true)
		}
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
	policy := failedCreatePlanPolicy{onFailed: onFailed, onCreateTimeout: onCreateTimeout, window: window, wait: wait,
		groupsAdvice: func() string { return r.plannedGroupsAdvice(ctx, req, resp, id.ValueString()) },
		resizing:     len(changedClusterPoolCounts(ctx, req, resp)) != 0}
	v := policy.planCreateVerdict(id.ValueString(), remoteDetail, failure, event, record)
	r.planVerdict(ctx, req, resp, v, record.failed())
}

func (r *clusterResource) planVerdict(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, v createVerdict, failedCreate bool) {
	if v.replace && r.keepsFailedCreate(ctx, req, resp) {
		return
	}
	resp.Diagnostics.Append(v.diagnostics...)
	if v.replace {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, failedCreateReplacementPath, types.StringUnknown())...)
		resp.RequiresReplace = append(resp.RequiresReplace, failedCreateReplacementPath)
	} else if v.resume {
		if failedCreate {
			r.warnRefusedResumeEdit(ctx, req, resp)
		}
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
	groupsAdvice              func() string // It reads the cluster, so call it only to print it.
	resizing                  bool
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
	return min(create, configuredTimeout(ctx, limits.Update, cmp.Or(cfg.clusterUpdate(), DefaultClusterUpdateTimeout), &resp.Diagnostics))
}

func (policy failedCreatePlanPolicy) planCreateVerdict(id, remoteDetail string, failure failedRead, event heldCreatePoll, record createRecord) (v createVerdict) {
	advanced := advance(createEvidence(record), event)
	createFailed := waitsOnFailed(policy.onFailed, failure) && ownCreateFailure(record, event.now, false)
	kept := policy.onFailed.ValueString() == failedKept
	if !kept && !policy.onFailed.IsUnknown() && advanced.record.matches(event.now) {
		v.replace = true
		v.diagnostics.AddWarning(fmt.Sprintf("The plan replaces cluster %q after its create failed", id),
			redactDiagnosticText(fmt.Sprintf("The platform still reports the cluster `failed`%s. A destroy-first replacement deletes UID %s if deletion succeeds. Check the order before applying. A create-before-destroy attempt can claim or refuse the cluster first. To keep the cluster, set `on_failed = \"keep\"`.", remoteDetail, advanced.record.UID)))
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
		what = "That's what cancelling its operation leaves, so no recovery is planned. " + limits
	case kept:
		what = "`on_failed` is `keep`, so no recovery is planned. " + limits
	case createFailed:
		what = fmt.Sprintf("The create operation failed. The platform can still bring it back to `active`. The plan updates it. `terraform apply` waits until it recovers or stays `failed` for %s after its operation completed. "+
			"If it stays `failed` that long, the apply fails, and the next plan replaces the cluster while it's still `failed`. "+
			"If the create timeout ends first, nothing is deleted and the next plan tries again. "+applyPlansAgain, shortDuration(policy.window))
	case policy.resizing:
		v.diagnostics.AddWarning(summary, redactDiagnosticText(fmt.Sprintf(
			"The platform reports the cluster `failed`%s. If apply refuses the resize, plan again once the cluster is active.", failure.Detail)))
		return v
	default:
		what = fmt.Sprintf("The provider couldn't confirm that the original create operation failed. The platform can still bring it back to `active`. The plan updates it. `terraform apply` waits up to %s for it to recover. If it doesn't, the apply fails. "+
			"Applying this plan deletes nothing. "+applyPlansAgain, shortDuration(policy.wait))
	}
	detail := fmt.Sprintf("The platform reports the cluster `failed`%s. %s", failure.Detail, what)
	if !createFailed && v.resume {
		detail += " " + policy.groupsAdvice() + failedAdvice(advanced.record.recoversUnattended(policy.onCreateTimeout))
	}
	if v.resume {
		detail += " To skip recovery, set `on_failed = \"keep\"`. That also keeps this cluster."
	}
	v.diagnostics.AddWarning(summary, redactDiagnosticText(detail))
	return v
}

// applyPlansAgain warns that this plan may not be the one that's applied. The
// proof of a failed create can come between the two.
const applyPlansAgain = "`terraform apply` without a saved plan plans again. " +
	"If the platform shows by then that this cluster's create failed for good, that plan replaces the cluster, which deletes this one."

func failedAdvice(keepsCreates bool) string {
	if keepsCreates {
		return "The provider plans no replacement without proof that this cluster's own create failed. Plan and apply the same configuration to wait again, or run `terraform destroy`."
	}
	return replaceAdvice(nameCluster, ResourceName(clusterResourceSuffix))
}

// failedWriteRefusal describes why the provider stopped a write to a failed
// cluster. It includes the platform's reason and the available recovery steps.
func (u *clusterUpdate) failedWriteRefusal(ctx context.Context, live cluster.Observation) error {
	kept := u.plan.OnFailed.ValueString() == failedKept
	return fmt.Errorf("the cluster has not settled. It's `failed`%s. No further change was sent. %s %s%s",
		clusterReadStates.detail(live), u.changesOnAFailedCluster(kept), u.unknownFailureAdvice(ctx),
		failedAdvice(!kept && u.record.recoversUnattended(u.plan.OnCreateTimeout)))
}

// changesOnAFailedCluster explains how to update a failed cluster and
// identifies the planned changes that block the update.
func (u *clusterUpdate) changesOnAFailedCluster(kept bool) string {
	var refused []string
	if !u.plan.NodePool.Equal(u.state.NodePool) {
		refused = append(refused, "`"+nameNodePool+"`")
	}
	if storageRaised(u.plan, u.state) {
		refused = append(refused, "`"+nameStorageCeiling+"`")
	}
	if u.changesSecurityGroups() {
		refused = append(refused, "`"+nameSecurityGroups+"`")
	}
	const taken = "To change its `tags`, `display_name`, `description` or `create_token` as it is, "
	takeOut := "take the change to " + strings.Join(refused, " and ") + " out of the configuration"
	switch {
	case kept && len(refused) == 0:
		return "It changed since the plan, so plan again."
	case kept:
		return "`on_failed` is `keep`, but a failed cluster takes no change to " + strings.Join(refused, " or ") + ". " + taken + takeOut + "."
	case len(refused) == 0:
		return taken + "set `on_failed = \"keep\"`."
	}
	return taken + "set `on_failed = \"keep\"` and " + takeOut + "."
}

func clusterWaitsOutFailed(on bool) func(context.Context, string, privateState) bool {
	if !on {
		return nil
	}
	return func(ctx context.Context, was string, private privateState) bool {
		return was == failedState && lastFailed(ctx, private).waits()
	}
}

// repairsGroups reports whether the plan calls for resending the failed
// cluster's security groups. `on_failed = "keep"` plans no recovery, and a
// cancelled change stays cancelled.
func repairsGroups(ctx context.Context, private privateState, state, onFailed types.String) bool {
	execution, _ := clusterGroupsExecutionKey.get(ctx, private)
	return execution != "" && state.ValueString() == failedState && onFailed.ValueString() != failedKept && lastFailed(ctx, private).waits()
}

func (u *clusterUpdate) unknownFailureAdvice(ctx context.Context) string {
	if ownCreateFailure(u.record, u.confirmation, u.wasBuilt()) {
		return ""
	}
	return u.h.ruleOutGroups(ctx, unknownFailureAdvice(u.h.target, u.h.id, !u.plan.SecurityGroups.IsUnknown(), u.observed.SecurityGroups))
}

// ruleOutGroups drops the group advice if the failed operation can't be a group
// change. Without a client, or if the read fails, the advice stays.
func (h heldCluster) ruleOutGroups(ctx context.Context, advice string) string {
	if advice != "" && h.client != nil && h.readFailed(ctx).ranStages() {
		return ""
	}
	return advice
}

func (r *clusterResource) plannedGroupsAdvice(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, id string) string {
	target, _, ok := plannedTarget(ctx, r.meta, tfsdk.Plan(req.State))
	if !ok {
		return ""
	}
	var configured, held types.List
	var uid types.String
	resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root("uid"), &uid)...)
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root(nameSecurityGroups), &configured)...)
	resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root(nameSecurityGroups), &held)...)
	h := heldCluster{r.meta.Client, target, id, uid.ValueString()}
	return h.ruleOutGroups(ctx, unknownFailureAdvice(target, id, !configured.IsNull(), held))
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
