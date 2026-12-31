package provider

import (
	"context"
	"fmt"
	"maps"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func refusedAtApply(bound string, waits bool) string {
	return fmt.Sprintf(" The apply checks this again. If it still holds, the apply fails before it changes "+
		"anything on this cluster. `terraform destroy` isn't affected."+dependentsGoFirst(nameCluster)+
		" To leave the version as it is, set `cluster_type` to %q, the version in state.", bound) + keepFailed(waits)
}

func keepFailed(waits bool) string {
	if !waits {
		return ""
	}
	return " Set `on_failed = \"keep\"` too, or the next apply waits for the `failed` cluster and fails if it " +
		"stays `failed`."
}

func sentNothing(bound string, waits bool) string {
	return fmt.Sprintf(" This apply sent nothing that changes the cluster. To apply the rest of the "+
		"configuration, set `cluster_type` back to %q, the version in state.", bound) + keepFailed(waits)
}

// upgradesFrom returns the state expected at the start of the upgrade. A
// planned group repair runs first. Success restores `active`, and another
// failure stops the update.
func upgradesFrom(ctx context.Context, private privateState, state, onFailed types.String) k0rdent.ClusterState {
	if repairsGroups(ctx, private, state, onFailed) {
		return k0rdent.ClusterStateActive
	}
	return k0rdent.ClusterState(state.ValueString())
}

func (u *clusterUpdate) refuseVersionChange(ctx context.Context, private privateState) bool {
	plan, state, diags := u.plan, u.state, &u.resp.Diagnostics
	want, bound := plan.ClusterType.ValueString(), boundRef(state)
	change, refusal := classifyRefChange(want, bound, upgradesFrom(ctx, private, state.State, plan.OnFailed))
	if change == refUpgrade || change == refUnchanged && classifiedAsUpgrade(want, boundRef(u.prior)) {
		refusal = u.refuseUpgradePools(ctx, want, bound)
	}
	if diags.HasError() || refusal == "" {
		return diags.HasError()
	}
	advice := " This apply sent nothing that changes the cluster."
	if !strings.Contains(refusal, missingUpgradePool) {
		advice = sentNothing(bound, change == refRefused && advisesKeep(ctx, private, plan.OnFailed))
	}
	diags.AddAttributeError(path.Root(nameClusterType), versionRefusal, redactDiagnosticText(refusal+advice))
	return true
}

func (u *clusterUpdate) refuseUpgradePools(ctx context.Context, want, bound string) string {
	diags, h := &u.resp.Diagnostics, u.h
	wantPools, d := clusterPoolsFromModel(ctx, u.plan.NodePool)
	diags.Append(d...)
	if diags.HasError() {
		return ""
	}
	answer := h.readUpgradePools(ctx, h.get(ctx), wantPools)
	if answer.accepted() && stillSettling(clusterReadStates, *answer.cluster) &&
		upgradeReadOmittedPool(ctx, answer.cluster.SettledSizes().ByID, wantPools) {
		if u.resumesCreate() && u.state.State.ValueString() != settledState {
			// Recovery repeats this check once the cluster is active.
			reported := answer.cluster.SettledSizes().ByID
			maps.DeleteFunc(wantPools, func(id string, _ int) bool {
				_, present := reported[id]
				return !present
			})
		} else {
			if !u.awaitRunningOperation(ctx, "The cluster didn't settle before the node pool check", "Nothing was sent.") {
				return ""
			}
			bound = boundRef(u.state)
			answer = h.readUpgradePools(ctx, h.classifyAnswer(clusterAnswer{cluster: &u.live}), wantPools)
		}
	}
	have, ok := nodeCountsOf(ctx, answer, diags)
	if !ok {
		return ""
	}
	if clusterTypeRefEquivalent(want, bound) != refMismatch ||
		clusterTypeRefEquivalent(want, deref(answer.cluster.ClusterType)) != refMismatch {
		return (upgradeRoute{}).refuseMissingPool(have, wantPools)
	}
	_, _, refusal, _ := u.r.checkRoute(ctx, h.target, want, bound, have, wantPools, diags)
	return refusal
}
