package provider

import (
	"context"
	"errors"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

func (u *clusterUpdate) admitChange(ctx context.Context, private privateState) bool {
	resp := u.resp
	if from, to, lowered := storageLowered(u.plan, u.state); lowered {
		addLoweredCeilingError(&resp.Diagnostics, from, to)
		return false
	}
	return u.admitPoolMetadata(ctx) && u.admitSavedScale(ctx) &&
		!u.refuseEmptyPoolScale(ctx, &resp.Diagnostics) &&
		!u.r.refuseVersionChange(ctx, u.h, u.plan, u.state, private, &resp.Diagnostics)
}

const staleSavedClusterScale = "The saved cluster scale plan is stale"

func (u *clusterUpdate) admitSavedScale(ctx context.Context) bool {
	if !u.hasSavedPlanBase() {
		return true
	}
	want, d := clusterPoolSizes(ctx, u.plan.NodePool)
	prior, d2 := clusterPoolSizes(ctx, u.prior.NodePool)
	diags := &u.resp.Diagnostics
	diags.Append(d...)
	diags.Append(d2...)
	unmanaged, present := clusterUnmanagedPoolCountsKey.get(ctx, u.req.Private)
	u.unmanagedPoolCountsKnown = present && unmanaged != nil
	u.recordSavedPoolMembership(want, prior, unmanaged)
	if err := u.checkSavedPoolMembership(u.confirmedPoolCounts); err != nil {
		diags.AddError(staleSavedClusterScale, err.Error())
		return false
	}
	if change, _ := classifyRefChange(u.plan.ClusterType.ValueString(), boundRef(u.prior), ""); change == refUpgrade {
		if err := u.admitUpgradePoolBase(ctx, want, prior); err != nil {
			diags.AddError(staleSavedClusterScale, err.Error())
		}
		return !diags.HasError()
	}
	for _, pool := range sortedKeys(want) {
		before, recorded := prior[pool]
		current, known := u.confirmedPoolCounts[pool]
		if recorded && known && stalePoolBase(want[pool], before, current) {
			err := staleClusterPool(pool)
			diags.AddError(staleSavedClusterScale, err.Error())
		}
	}
	return !diags.HasError()
}

func (u *clusterUpdate) refuseEmptyPoolScale(ctx context.Context, diags *diag.Diagnostics) bool {
	if !u.r.guardsEmptyPoolScale() {
		return false
	}
	want, have, poolDiags := u.poolCounts(ctx, u.observed)
	diags.Append(poolDiags...)
	return u.r.refusePoolGrowth(want, have, diags, "Apply refused before changing the cluster.")
}

// Projection preserves a configured count when the platform omits a pool.
// Only the final response can confirm that the pool exists.
func (u *clusterUpdate) checkConfirmedPools(ctx context.Context, upgrading bool) diag.Diagnostics {
	if u.req.Config.Raw.Type() == nil || u.req.Config.Raw.IsNull() {
		return nil
	}
	var pools types.Map
	diags := u.req.Config.GetAttribute(ctx, path.Root(nameNodePool), &pools)
	if diags.HasError() {
		return diags
	}
	counts, d := clusterPoolSizes(ctx, pools)
	diags.Append(d...)
	prior, d := clusterPoolSizes(ctx, u.prior.NodePool)
	diags.Append(d...)
	for _, id := range sortedKeys(counts) {
		count := counts[id]
		live, present := u.confirmedPoolCounts[id]
		before, managed := prior[id]
		switch {
		case present && managed && keptCountDrifted(before, count, live) && u.recoveryWrites():
			diags.AddError("The node pool changed during recovery", fmt.Sprintf("Pool %q now has %d nodes. The plan kept %d. Plan again before resizing the pool.", id, live, count))
		case !present && count > 0 && (managed || !upgrading):
			// A new pool may first appear on the target version. Final readback
			// must confirm it along with every pool managed before the upgrade.
			diags.AddError("Could not confirm the cluster's node count", fmt.Sprintf("The platform omitted pool %q. State retains the previous count. Plan again when the platform reports the pool.", id))
		}
	}
	return diags
}

func (u *clusterUpdate) checkRecoveryEvidence(ctx context.Context, got clusterModel, upgrading bool) diag.Diagnostics {
	diags := u.checkConfirmedPools(ctx, upgrading)
	if got.ClusterTypeResolved.ValueString() == "" && (u.sawBinding || u.prior.ClusterTypeResolved.ValueString() != "") {
		diags.AddError("Could not confirm the cluster type binding", "An earlier read reported the binding, but the latest response omitted it. Plan again when the platform reports the cluster type.")
	}
	return diags
}

// A tag edit can send both text fields. A value unchanged in the plan
// must not overwrite a concurrent edit discovered during recovery.
func (u *clusterUpdate) checkRecoveryEdit(ctx context.Context) bool {
	if !u.unconfirmed || u.state.State.ValueString() != settledState {
		return true
	}
	d := &u.resp.Diagnostics
	change, _ := classifyRefChange(u.plan.ClusterType.ValueString(), boundRef(u.state), k0rdent.ClusterState(u.state.State.ValueString()))
	d.Append(u.checkRecoveryEvidence(ctx, u.observed, change == refUpgrade)...)
	if u.plan.DisplayName.Equal(u.prior.DisplayName) && !u.plan.DisplayName.Equal(u.observed.DisplayName) {
		reportResumeDrift(d, nameDisplayName)
	}
	if u.plan.Description.Equal(u.prior.Description) && !u.plan.Description.Equal(u.observed.Description) {
		reportResumeDrift(d, nameDescription)
	}
	return !d.HasError()
}

func keptCountDrifted(before, count, live int64) bool {
	return before == count && live != count
}

// confirmGroupsRepair compares the live cluster with the failed one the plan
// read, before any group list goes out.
func (u *clusterUpdate) confirmGroupsRepair() bool {
	if u.claim != nil || u.prior.State.ValueString() != failedState || !u.resendGroups && !u.changesSecurityGroups() {
		return true
	}
	diags, live := &u.resp.Diagnostics, u.observed.SecurityGroups
	active := u.confirmation.state == k0rdent.ClusterStateActive
	switch {
	case active && live.Equal(u.groupsToSend()):
		u.resendGroups = false // Somebody else repaired it with the same list.
	case !live.Equal(u.prior.SecurityGroups):
		addStaleRepair(diags, nameCluster, u.h.id)
		return false
	case active:
		u.resendGroups = false
	case u.confirmation.state == k0rdent.ClusterStateFailed && !u.confirmation.failedIn(u.groupsExecution):
		u.addUnknownFailure()
		return false
	}
	return true
}

// allowGroupsWrite is the write permit's share of confirmGroupsRepair.
func (u *clusterUpdate) allowGroupsWrite(ctx context.Context, got cluster.Observation, now clusterNow) (bool, error) {
	if ctx.Value(clusterGroupsPatchKey{}) != true || u.claim != nil || u.prior.State.ValueString() != failedState {
		return false, nil
	}
	held, diags := types.ListValueFrom(ctx, types.StringType, got.SecurityGroups)
	if diags.HasError() || !held.Equal(u.observed.SecurityGroups) {
		return false, errors.New("something else changed the cluster's security groups. Nothing was sent. Plan again")
	}
	return now.failedIn(u.groupsExecution), nil
}
