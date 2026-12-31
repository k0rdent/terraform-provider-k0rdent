package provider

import (
	"context"
	"fmt"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// A takeover may reduce node counts only if the original plan identified the
// cluster and the counts. During apply, Terraform replans the create. The
// provider can't inspect the original plan at that point, so it records the
// proposed removals as a resource value. Terraform stops the apply
// if that value changes.

// plannedShrinkKey leaves that value with the delete half of a replacement. The
// apply plans the create half when the old cluster is gone, and must show the
// same value again.
var plannedShrinkKey = privateKey[string]{"planned_shrink", "the nodes that a takeover removes"}

func takeoverShrinkSchema() schema.StringAttribute {
	return schema.StringAttribute{
		Computed: true,
		MarkdownDescription: "The nodes that a create removes when it takes over a larger cluster of an earlier apply. It names the pools, " +
			"their old and new counts, and the cluster's `uid`. An apply never removes nodes that its plan didn't show. " +
			"If the cluster changed after the plan, the apply stops with `Provider produced inconsistent final plan` and sends nothing. " +
			"Plan again then. It's null otherwise, and after the next refresh.",
		PlanModifiers: []planmodifier.String{nullUnlessPlanned{}},
	}
}

// nullUnlessPlanned plans null, which planTakeoverShrink replaces for a create.
type nullUnlessPlanned struct{ described }

func (nullUnlessPlanned) PlanModifyString(_ context.Context, _ planmodifier.StringRequest, resp *planmodifier.StringResponse) {
	if resp.PlanValue.IsUnknown() {
		resp.PlanValue = types.StringNull()
	}
}

// takeoverShrink says which pools of a live cluster get fewer nodes. It's ""
// when none does.
func takeoverShrink(uid string, live, want map[string]int64) string {
	var lowered []string
	for _, id := range sortedKeys(want) {
		if have, known := live[id]; known && want[id] < have {
			lowered = append(lowered, fmt.Sprintf("%s from %d to %d", id, have, want[id]))
		}
	}
	if len(lowered) == 0 {
		return ""
	}
	return strings.Join(lowered, ", ") + " in the cluster with the uid " + uid
}

func (r *clusterResource) planTakeoverShrink(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if !req.State.Raw.IsNull() || resp.Plan.Raw.IsNull() || resp.Diagnostics.HasError() {
		return
	}
	shrink := r.shrinkOfThisCreate(ctx, req, resp)
	if resp.Diagnostics.HasError() {
		return
	}
	if shrink == "" {
		resp.Diagnostics.Append(plannedShrinkKey.clear(ctx, resp.Private)...)
		return
	}
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(takeoverShrinkAttribute), shrink)...)
	resp.Diagnostics.Append(plannedShrinkKey.set(ctx, resp.Private, shrink)...)
}

func (r *clusterResource) shrinkOfThisCreate(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) string {
	token := configuredCreateToken(ctx, req.Config, &resp.Diagnostics)
	adopt := configuredAdoptUID(ctx, req.Config, &resp.Diagnostics)
	target, id, known := plannedTarget(ctx, r.meta, resp.Plan)
	if token.IsNull() && adopt.IsNull() || !known {
		return ""
	}
	h := heldCluster{client: r.meta.Client, target: target, id: id}
	live := readPlannedCluster(ctx, h)
	if !live.accepted() {
		return r.meta.plannedShrinks.of(placeOf(nameCluster, target, "", id))
	}
	held := createTokenOf(presentMap(live.cluster.Tags))
	if goingAway(stateString(live.cluster.State)) || !mayTakeOverLive(token, adopt, id, createLookup{found: true, uid: live.uid, token: held}) {
		return ""
	}
	var planned types.Map
	resp.Diagnostics.Append(resp.Plan.GetAttribute(ctx, path.Root(nameNodePool), &planned)...)
	want, diags := clusterPoolSizes(ctx, planned)
	resp.Diagnostics.Append(diags...)
	shrink := takeoverShrink(live.uid, live.cluster.SettledSizes().ByID, want)
	if shrink != "" {
		resp.Diagnostics.AddAttributeWarning(path.Root(nameNodePool), fmt.Sprintf("Cluster %q exists and would lose nodes", id), redactDiagnosticText(fmt.Sprintf(
			"If this plan lists a create for it, the apply takes the cluster over and lowers its node counts: %s. To keep the nodes, raise `node_count` first.\n\n"+
				"The apply does this only while the cluster is as shown here. If it has changed, Terraform stops with \"Provider produced inconsistent final plan\", "+
				"and nothing is sent. Plan again then, and check the new counts.", shrink)))
	}
	return shrink
}

// mayTakeOverLive reports whether a create could take the live cluster over. A
// proof that's known only at apply counts until something contradicts it.
func mayTakeOverLive(token, adopt types.String, id string, live createLookup) bool {
	key := createKey{id: id, hasTags: true, token: token.ValueString(), durableToken: !token.IsNull(), adoptUID: adopt.ValueString()}
	switch {
	case key.proves(id, live) != "":
		return true
	case token.IsUnknown() && live.token != "":
		return true
	default:
		return adopt.IsUnknown() && !key.contradicts(live.token)
	}
}

// refuseUnplannedShrink stops a takeover before its first write if it would
// remove nodes that the plan didn't show.
func refuseUnplannedShrink(ctx context.Context, plan clusterModel, uid string, live map[string]int64, diags *diag.Diagnostics) {
	want, more := clusterPoolSizes(ctx, plan.NodePool)
	diags.Append(more...)
	shrink := takeoverShrink(uid, live, want)
	if shrink == "" || shrink == plan.TakeoverShrink.ValueString() {
		return
	}
	diags.AddError("The plan didn't show that this cluster loses nodes", redactDiagnosticText(fmt.Sprintf(
		"The create found cluster %q of an earlier apply. Taking it over would lower its node counts: %s. The cluster appeared or changed after the plan, "+
			"so nothing was changed and no state was recorded. Plan again, and check the counts before you apply.", plan.ID.ValueString(), shrink)))
}
