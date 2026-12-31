package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
)

// Terraform taints the row of every create that returns an error, and plans the
// replacement of a tainted row without telling the provider about that row. A
// cluster that is or was `active` can be in use, so its row carries a mark. It's
// an attribute because Terraform hands no private data to the replacement, and
// with `-refresh=false` reads nothing else.

func doubtfulCreateSchema() schema.StringAttribute {
	return schema.StringAttribute{
		Computed: true,
		MarkdownDescription: "The cluster's `uid`, if its create ended in an error although the cluster is or was `active`. While the resource is tainted, " +
			"an apply doesn't replace that cluster unless `allow_replace` is `true`. The next update in place clears it. It's null otherwise.",
		PlanModifiers: []planmodifier.String{nullUnlessPlanned{}},
	}
}

// UpgradeResourceState is the only call that shows the provider a tainted row
// in a run without a refresh.
func (s *registeringServer) UpgradeResourceState(ctx context.Context, req *tfprotov6.UpgradeResourceStateRequest) (*tfprotov6.UpgradeResourceStateResponse, error) {
	if meta := s.creates.configured(); meta != nil && req.TypeName == ResourceName(clusterResourceSuffix) && req.RawState != nil {
		var row struct {
			UID      string `json:"uid"`
			State    string `json:"state"`
			Doubtful string `json:"doubtful_create"`
		}
		if json.Unmarshal(req.RawState.JSON, &row) == nil && row.Doubtful != "" && row.Doubtful == row.UID {
			meta.doubtful.mark(row.UID, row.State)
		}
	}
	return s.redactingProtocolServer.UpgradeResourceState(ctx, req)
}

// refreshDoubt marks a cluster that became `active` after its create failed.
func (c clusterRefresh) refreshDoubt(ctx context.Context, state *clusterModel) {
	was, live := c.prior.State.ValueString(), state.State.ValueString()
	unfinished := c.refreshOldCreate(ctx, live)
	switch {
	case live == settledState && (unfinished || was == failedState && c.createFailed(ctx)), live == creatingState && unfinished:
		// While it's `creating` the mark only counts once the platform says `active`,
		// for an apply without a refresh.
		state.DoubtfulCreate = types.StringValue(c.h.uid)
	case was == creatingState && live != settledState:
		state.DoubtfulCreate = types.StringNull()
	}
	if state.DoubtfulCreate.ValueString() == c.h.uid {
		c.r.meta.doubtful.mark(c.h.uid, live)
	}
}

// createFailed reports whether the failure in the row can be the create's. A
// cluster that failed later has the mark of a built one, and an imported one has a
// record only if the platform shows that its create failed. v0.1.0 doesn't say in
// any row what failed, and a refused replacement leaves its plan in place of the
// private data.
func (c clusterRefresh) createFailed(ctx context.Context) bool {
	if markedBuilt(ctx, c.req.Private, c.h.uid) {
		return false
	}
	_, refused := doubtfulPlanKey.get(ctx, c.req.Private)
	record := loadCreateRecord(ctx, c.req.Private, c.h.uid)
	return c.fromOld || refused || record.Execution != "" || record.TokenSent
}

// oldCreateKey holds the UID of a cluster that was still `creating` when this
// version first read its row from v0.1.0. That read saves the UID and the state,
// so the row looks like any other afterwards.
var oldCreateKey = privateKey[string]{"old_create", "the create that v0.1.0 didn't see end"}

// refreshOldCreate reports whether v0.1.0 gave up on the create of this row. It
// saved no UID attribute in any row, and no state in the row of such a create.
// A refresh by v0.1.0 could add `creating` later, which only a create leaves.
func (c clusterRefresh) refreshOldCreate(ctx context.Context, live string) bool {
	private, was := c.req.Private, c.prior.State.ValueString()
	uid, _ := oldCreateKey.get(ctx, private)
	old := c.fromOld && (was == "" || was == creatingState) ||
		uid == c.h.uid && was == creatingState
	switch {
	case c.resp.Private == nil:
	case old && live == creatingState:
		c.resp.Diagnostics.Append(oldCreateKey.set(ctx, c.resp.Private, c.h.uid)...)
	case uid != "":
		c.resp.Diagnostics.Append(oldCreateKey.clear(ctx, c.resp.Private)...)
	}
	return old
}

// markDoubtfulCreate marks the row of a create that returned an error although
// the cluster was `active`. If the cluster may be older than this create, it only
// says so. A cluster that is being deleted is in no doubt.
func markDoubtfulCreate(ctx context.Context, observed *clusterCreateObservation, resp *resource.CreateResponse) {
	if !resp.Diagnostics.HasError() || observed.uid == "" || resp.State.Raw.IsNull() {
		return
	}
	var id, saved types.String
	resp.Diagnostics.Append(resp.State.GetAttribute(ctx, path.Root("id"), &id)...)
	resp.Diagnostics.Append(resp.State.GetAttribute(ctx, path.Root(nameState), &saved)...)
	if goingAway(saved.ValueString()) {
		return
	}
	if !observed.sawActive && !observed.activeAfterFailure {
		if observed.createdHere || observed.neverActive {
			return
		}
		// With `create_before_destroy` this create follows a row that may carry the
		// mark, and Terraform doesn't show it. That row can be gone at the next
		// replacement. Its mark here would also stop the replacement of a failed
		// create whose row was lost.
		resp.Diagnostics.AddError(fmt.Sprintf("Cluster %q may be in use, and the next apply can delete it", id.ValueString()),
			redactDiagnosticText("An earlier request may have created it, and this apply can't tell whether it was `active` before. "+
				"Terraform marks it tainted, so the next apply can delete it and create a new one.\n\n"+doubtfulAdvice))
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root(doubtfulCreateAttribute), types.StringValue(observed.uid))...)
	report := resp.Diagnostics.AddError
	if saved.ValueString() != failedState {
		report = resp.Diagnostics.AddWarning // The create's own error has the way to keep the cluster.
	}
	report(fmt.Sprintf("Cluster %q may be in use", id.ValueString()),
		redactDiagnosticText("The platform reported it `active` during this apply. Terraform marks it tainted, but the next apply doesn't replace it and ends in an error.\n\n"+doubtfulAdvice))
}

// doubtfulPlan is what a plan leaves for the delete half of a replacement. The
// plan of a destroy has none.
type doubtfulPlan struct {
	// UID is the doubtful cluster under the planned name.
	UID string `json:"uid,omitempty"`
	// ID is the planned name, or "" if it isn't known.
	ID string `json:"id,omitempty"`
	// Allowed is `allow_replace` in the configuration.
	Allowed bool `json:"allowed,omitempty"`
	// TokenDigest comes from the configuration. The row can hold another
	// deployment's last observed tag, and Delete gets no configuration.
	TokenDigest string `json:"token_digest,omitempty"`
	// SetAside marks a row that `create_before_destroy` set aside.
	SetAside bool `json:"set_aside,omitempty"`
}

var doubtfulPlanKey = privateKey[doubtfulPlan]{"doubtful_create", "the doubtful create of the cluster"}

// doubts reports whether a row of the cluster has a mark that counts. While that
// row says `creating`, it only counts once the platform says `active`.
func (r *clusterResource) doubts(uid, live string) bool {
	state, marked := r.meta.doubtful.markOf(uid)
	return marked && (state != creatingState || live == settledState)
}

// allowsReplace reads the opt-in from the plan. The replace guard is what acts on
// it, so no code takes it from the model.
func allowsReplace(ctx context.Context, plan tfsdk.Plan, diags *diag.Diagnostics) bool {
	var allowed types.Bool
	diags.Append(plan.GetAttribute(ctx, path.Root(allowReplaceAttribute), &allowed)...)
	return allowed.ValueBool()
}

// planDoubtful can't stop the create of a `create_before_destroy` replacement.
// Terraform plans that create again in the apply, after it set the tainted row
// aside, and hands over neither the row nor this private data.
func (r *clusterResource) planDoubtful(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, seen seenCreate) {
	if r.meta == nil || !req.State.Raw.IsNull() || resp.Plan.Raw.IsNull() {
		return
	}
	var id types.String
	resp.Diagnostics.Append(resp.Plan.GetAttribute(ctx, path.Root("id"), &id)...)
	plan := doubtfulPlan{ID: id.ValueString(), Allowed: allowsReplace(ctx, resp.Plan, &resp.Diagnostics)}
	if token := configuredCreateToken(ctx, req.Config, &resp.Diagnostics).ValueString(); token != "" {
		plan.TokenDigest = tokenDigest(token)
	}
	if !plan.Allowed && seen.live.uid != "" {
		r.meta.doubtful.planUnwarned(seen.live.uid, seen.live.state)
	}
	if r.doubts(seen.live.uid, seen.live.state) {
		plan.UID = seen.live.uid
	}
	r.warnOfDoubt(seen.live.uid, plan.ID, &resp.Diagnostics)
	resp.Diagnostics.Append(doubtfulPlanKey.set(ctx, resp.Private, plan)...)
}

// warnOfDoubt warns once of a doubtful cluster under the name of a planned
// create. Terraform can plan that create before it reads the marked row, so the
// plan of that row's delete asks too.
func (r *clusterResource) warnOfDoubt(uid, id string, diags *diag.Diagnostics) {
	if _, marked := r.meta.doubtful.markOf(uid); !marked {
		return
	}
	if live, planned := r.meta.doubtful.takeUnwarned(uid); planned && r.doubts(uid, live) {
		diags.AddWarning(fmt.Sprintf("Cluster %q may be in use", id), redactDiagnosticText(doubtfulCause+"\n\n"+doubtfulAdvice))
	}
}

// planSetAside marks the delete of a row that `create_before_destroy` set aside.
// Terraform plans deposed deletes again during apply. The first replacement
// apply signals the delete by creating the new cluster first.
func (r *clusterResource) planSetAside(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	prior, _ := doubtfulPlanKey.get(ctx, req.Private)
	resp.Diagnostics.Append(doubtfulPlanKey.clear(ctx, resp.Private)...)
	if r.meta == nil || !req.Plan.Raw.IsNull() || req.State.Raw.IsNull() {
		return
	}
	// A failed delete keeps its planned private data. Keep checking ownership
	// on retries, independently of the checks that apply only to a new replacement.
	if prior.SetAside {
		resp.Diagnostics.Append(deposedTokenKey.set(ctx, resp.Private, true)...)
	}
	setAside, allowed := r.meta.doubtful.replacementCreates()
	if setAside || deletesReplaced(ctx) {
		if setAside {
			resp.Diagnostics.Append(doubtfulPlanKey.set(ctx, resp.Private, doubtfulPlan{SetAside: true})...)
		}
		retained, _ := deposedTokenKey.get(ctx, req.Private)
		if !prior.SetAside && !retained && !allowed {
			r.planDeposedToken(ctx, req, resp)
		}
		return
	}
	var id types.String
	resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root("id"), &id)...)
	r.warnOfDoubt(heldUID(ctx, req.Private), id.ValueString(), &resp.Diagnostics)
}

func (r *clusterResource) planDeposedToken(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	resp.Diagnostics.Append(deposedTokenKey.set(ctx, resp.Private, true)...)
	state := decodeModel[clusterModel](ctx, req.State.Get, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	target, ok := resolveScope(r.meta, state.Region, state.Project, &resp.Diagnostics)
	if ok {
		// The destroy plan has no configuration. The pre-write read compares
		// the new create's configured digest alongside the old row's UID.
		digest := r.meta.doubtful.createdTokenFor(target, state.CreateTokenDigest.ValueString())
		resp.Diagnostics.Append(deposedConfiguredTokenKey.set(ctx, resp.Private, digest)...)
	}
}

const doubtfulReason = "Its create ended in an error, or it failed before this provider saw it finish. The platform reports it `active` or did so before, so it can be in use."

const doubtfulCause = doubtfulReason + " If this plan replaces it, the apply ends in an error and deletes nothing. " +
	"With `create_before_destroy` it deletes nothing either, but takes an `active` cluster over again without an error. " +
	"If this plan destroys it at another address, such as an old `for_each` key, the apply does delete it. A `moved` block to this address keeps it."

var doubtfulAdvice = "To keep the cluster, set `on_failed = \"keep\"` on this resource, run " + shellCommands("terraform untaint '<address>'") + ", " + addressHint(ResourceName(clusterResourceSuffix)) +
	", and apply again. Leave `on_failed = \"keep\"` in the configuration for as long as the cluster is `failed`. Without it a later apply replaces the cluster.\n\nTo delete it and create a new one, set `allow_replace = true` on this resource, apply again, then remove `allow_replace`. " +
	"With `create_before_destroy` the create would only find the same cluster, so remove that setting first.\n\n`terraform destroy` deletes it either way."

func addDoubtfulError(id string, renamed bool, diags *diag.Diagnostics) {
	advice := doubtfulAdvice
	if renamed {
		advice = fmt.Sprintf("The configuration has another `id`. To keep the cluster, set `id` back to %q first, and do the following too.\n\n", id) + advice
	}
	diags.AddError(fmt.Sprintf("This apply doesn't replace cluster %q", id), redactDiagnosticText(
		doubtfulReason+" Nothing was sent, and the row stays in state. "+
			"If you marked it with `terraform taint`, this apply is refused for the same reason.\n\n"+advice))
}

// refusesDoubtfulDelete stops the delete half of a replacement before anything is
// sent.
func (r *clusterResource) refusesDoubtfulDelete(ctx context.Context, h heldCluster, state clusterModel, req resource.DeleteRequest, resp *resource.DeleteResponse) bool {
	planned, replaces := doubtfulPlanKey.get(ctx, req.Private)
	if !replaces || planned.Allowed || planned.SetAside || h.uid == "" || goingAway(state.State.ValueString()) {
		return false
	}
	if planned.UID != h.uid && !r.doubts(h.uid, "") {
		return false
	}
	addDoubtfulError(h.id, planned.ID != h.id, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root(doubtfulCreateAttribute), types.StringValue(h.uid))...)
	return true
}

// refusesSetAside stops the delete of a doubtful cluster in the apply that made
// another one. The next apply deletes it, because it creates nothing.
func (r *clusterResource) refusesSetAside(ctx context.Context, h heldCluster, state clusterModel, req resource.DeleteRequest, resp *resource.DeleteResponse) bool {
	planned, _ := doubtfulPlanKey.get(ctx, req.Private)
	if !planned.SetAside || goingAway(state.State.ValueString()) || !r.doubts(h.uid, settledState) {
		return false
	}
	resp.Diagnostics.AddError(fmt.Sprintf("Cluster %q may be in use, and the next apply deletes it", h.id), redactDiagnosticText(fmt.Sprintf(
		doubtfulReason+" With `create_before_destroy`, Terraform replaced it by another cluster and set it aside for deletion. This apply created a cluster, so it doesn't delete this one yet. "+
			"Nothing was deleted, and both clusters exist.\n\n"+
			"To delete cluster %[1]q, apply again. That apply doesn't ask again.\n\n"+
			"To keep it, don't apply again yet. Run "+shellCommands("terraform state rm '<address>'")+", %[2]s. That takes this cluster and the one that replaced it out of state, and deletes neither. "+
			"Then run %[3]s, with the `id` from the configuration in place of `<id>`. Cluster %[1]q then stays on the platform. To manage it, import it at an address of its own as %[4]s.",
		h.id, addressHint(ResourceName(clusterResourceSuffix)),
		shellCommands("terraform import '<address>' "+scopedImportID(h.target)("<id>")), scopedImportID(h.target)(h.id))))
	return true
}

// errClusterRecovered stops the delete of a cluster that the plan had as
// `failed`. The next refresh marks its row, so the apply after that asks.
var errClusterRecovered = errors.New("the cluster isn't `failed` any more, so it changed since the plan and can be in use. Nothing was deleted. " +
	"Plan again, without `-refresh=false`. If that plan still replaces the cluster, its apply deletes nothing either, and its error says how to keep the cluster or replace it")

// deletesUnsure reports the delete of a cluster that the row has as `failed`. It
// must not have recovered since the plan.
func deletesUnsure(ctx context.Context, state clusterModel, private privateState) bool {
	planned, replaces := doubtfulPlanKey.get(ctx, private)
	return replaces && !planned.Allowed && state.State.ValueString() == failedState && state.OnFailed.ValueString() != failedKept
}

var deposedTokenKey = privateKey[bool]{"deposed_token_check", "the old cluster's token check"}
var deposedConfiguredTokenKey = privateKey[string]{"deposed_configured_token", "the old cluster's configured token digest"}

func plannedDeposedDelete(ctx context.Context, private privateState) bool {
	plan, _ := doubtfulPlanKey.get(ctx, private)
	retained, _ := deposedTokenKey.get(ctx, private)
	return plan.SetAside || retained
}
