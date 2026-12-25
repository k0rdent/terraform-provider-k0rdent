package provider

import (
	"context"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

func (u *clusterUpdate) writeChanges(ctx context.Context) bool {
	md, metadataChanged, diags := u.metadataPatch(ctx)
	u.resp.Diagnostics.Append(diags...)
	if u.resp.Diagnostics.HasError() {
		return false
	}
	u.metadataChanged = metadataChanged || u.retag || u.claimReceipt != ""

	if !u.confirmGroupsRepair() {
		return false
	}
	// The platform takes a group change on a failed cluster, and applying it
	// brings the cluster back. Every other write here needs it active.
	if u.state.State.ValueString() == failedState && u.changesSecurityGroups() && (!u.writeSecurityGroups(ctx) || !u.confirm(ctx)) {
		return false
	}
	if !u.writeMetadata(ctx, md) {
		return false
	}
	// A post-PATCH read may already include a concurrent resize. It cannot
	// authorize a compensating scale that was never in the plan.
	if u.metadataOnly {
		return u.confirm(ctx)
	}
	return u.writeSecurityGroups(ctx) && u.writeStorage(ctx) && u.writePoolMetadata(ctx) && u.upgradeOrScale(ctx)
}

func (u *clusterUpdate) upgradeOrScale(ctx context.Context) bool {
	resp := u.resp
	if (u.metadataChanged || u.queued) && (!u.confirm(ctx) || !u.checkRecoveryEdit(ctx)) {
		return false
	}
	if u.upgradePools != nil {
		ctx = context.WithValue(ctx, upgradePoolBaseKey{}, u.upgradePools)
	}
	switch change, _ := classifyRefChange(u.plan.ClusterType.ValueString(), boundRef(u.state),
		k0rdent.ClusterState(u.state.State.ValueString())); change {
	case refUpgrade, refRefused:
		u.queued = true
		ctx = context.WithValue(ctx, clusterVersionBaseKey{}, u.versionBase())
		recording := u.recording()
		recording.unadded = u.poolsThePlanAdds()
		resp.Diagnostics.Append(u.r.upgrade(ctx, recording, u.addedPools, u.introducedPoolSets)...)
	default:
		want, have, d := u.poolCounts(ctx, u.state)
		resp.Diagnostics.Append(d...)
		if !resp.Diagnostics.HasError() && !u.r.blocksResize(want, have, &resp.Diagnostics) {
			up, down := poolChanges(want, have)
			u.queued = u.queued || len(up.NodePools)+len(down.NodePools) > 0
			ctx = context.WithValue(ctx, clusterScaleBaseKey{}, have)
			_, scaleDiags := u.r.applyScale(ctx, u.recording(), up, down)
			resp.Diagnostics.Append(scaleDiags...)
		}
	}
	return !resp.Diagnostics.HasError()
}

// recording is where this update's writes record what they read back.
func (u *clusterUpdate) recording() clusterRecording {
	return clusterRecording{h: u.h, plan: u.plan, state: &u.resp.State, private: u.resp.Private}
}

// poolsThePlanAdds is the pools in the plan's `node_pool` that prior state's
// doesn't hold.
func (u *clusterUpdate) poolsThePlanAdds() map[string]bool {
	added, before := map[string]bool{}, u.prior.NodePool.Elements()
	for id := range u.plan.NodePool.Elements() {
		if _, held := before[id]; !held {
			added[id] = true
		}
	}
	return added
}

func (u *clusterUpdate) updateStates() stateKind[cluster.Observation] {
	states := clusterReadStates
	if u.metadataOnly && !u.queued && !u.leftFailed {
		states.settle = states.settle.afterMetadata()
	}
	return states
}

func (u *clusterUpdate) awaitWrites(ctx context.Context) bool {
	if u.queued || !u.leftFailed {
		if err := u.r.pollCluster(ctx, u.h, "the cluster to finish updating", u.afterWrites(u.updateReader("update poll")), u.updateStates()); err != nil {
			addClusterWaitError(&u.resp.Diagnostics, "The cluster did not settle after the change", changeKeepsRunning, err)
			return false
		}
	}
	return true
}
