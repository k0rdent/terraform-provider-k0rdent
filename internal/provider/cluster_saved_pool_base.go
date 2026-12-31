package provider

import (
	"context"
	"maps"

	"github.com/hashicorp/terraform-plugin-framework/diag"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

var clusterUnmanagedPoolCountsKey = privateKey[map[string]int64]{"cluster_unmanaged_pool_counts", "the observed counts of unmanaged cluster pools"}

// Refresh keeps unmanaged pools out of node_pool. An empty record certifies
// that a refresh found no unmanaged pool with a positive count. While an
// operation runs, a pool's count is the one from before it.
func recordUnmanagedPoolCounts(ctx context.Context, private privateWriter, state clusterModel, live *cluster.Observation) diag.Diagnostics {
	if !listsEveryPool(state) || state.NodePool.IsUnknown() {
		return clusterUnmanagedPoolCountsKey.clear(ctx, private)
	}
	counts := make(map[string]int64)
	managed := state.NodePool.Elements()
	for _, pool := range live.NodePools {
		if _, known := managed[pool.Id]; !known && pool.NodeCount > 0 {
			counts[pool.Id] = pool.NodeCount
		}
	}
	return clusterUnmanagedPoolCountsKey.set(ctx, private, counts)
}

// A cluster that's being created may not list every pool yet.
func listsEveryPool(state clusterModel) bool {
	return state.State.ValueString() == settledState || state.State.ValueString() == updatingState
}

// readMissingBaselines takes the live count as the starting count of each
// pool the plan adds and grows, when the state has no record of unmanaged
// pools. v0.1.0 wrote none, and `-refresh=false` skips the read that would.
//
// A pool the plan would shrink gets no baseline, because the plan never
// showed that nodes go away.
func (u *clusterUpdate) readMissingBaselines(prior map[string]int64) {
	live := u.live.SettledSizes()
	if !u.unmanagedTotalUnchanged(prior, live) {
		return
	}
	for i := range u.addedPools {
		pool := &u.addedPools[i]
		if current := live.ByID[pool.id]; !pool.baselineKnown && pool.known && current < pool.count {
			pool.unmanagedBaseline, pool.baselineKnown = current, true
		}
	}
}

// unmanagedTotalUnchanged reports whether the pools outside the saved
// `node_pool` still have as many nodes together as they had in the state.
// The state's `node_count` covers every pool, so it's the one trace v0.1.0
// left of them.
func (u *clusterUpdate) unmanagedTotalUnchanged(prior map[string]int64, live cluster.SettledSizes) bool {
	if !listsEveryPool(u.prior) || !hasKnownValue(u.prior.NodeCount) {
		return false
	}
	before, now := u.prior.NodeCount.ValueInt64(), live.Total
	for id := range u.prior.NodePool.Elements() {
		saved, known := prior[id]
		current, present := live.ByID[id]
		if !known || !present {
			return false
		}
		before, now = before-saved, now-current
	}
	var listed int64
	for _, count := range live.ByID {
		listed += count
	}
	// A total above the listed pools means that the answer left out a pool.
	return before == now && listed == live.Total
}

func (u *clusterUpdate) hasSavedPlanBase() bool {
	return u.h.uid != "" && u.ownershipSettled()
}

// Pool membership comes from the saved maps. A member with an unknown count
// still belongs to the map, and an unknown map cannot establish membership.
func (u *clusterUpdate) recordSavedPoolMembership(want, prior, unmanaged map[string]int64, recorded bool) {
	if u.plan.NodePool.IsUnknown() || u.prior.NodePool.IsUnknown() {
		return
	}
	before, planned := u.prior.NodePool.Elements(), u.plan.NodePool.Elements()
	for _, id := range sortedKeys(planned) {
		if _, existed := before[id]; !existed {
			count, known := want[id]
			u.addedPools = append(u.addedPools, savedPoolCount{id: id, count: count, known: known, unmanagedBaseline: unmanaged[id], baselineKnown: recorded})
		}
	}
	for _, id := range sortedKeys(before) {
		count, known := prior[id]
		if _, kept := planned[id]; !kept {
			u.removedPools = append(u.removedPools, savedPoolCount{id: id, count: count, known: known})
		} else if known {
			u.savedPoolIDs = append(u.savedPoolIDs, id)
		}
	}
}

func (u *clusterUpdate) discardCarriedCounts(want, have map[string]int) {
	if u.confirmedPoolCounts == nil {
		return
	}
	change, _ := classifyRefChange(u.plan.ClusterType.ValueString(), boundRef(u.observed), k0rdent.ClusterState(u.observed.State.ValueString()))
	for pool, planned := range want {
		// A read after a metadata write can omit a pool that admission saw.
		// Projection keeps its prior count, which cannot authorize a resize.
		if _, confirmed := u.confirmedPoolCounts[pool]; !confirmed && planned > 0 && (planned != have[pool] || change != refUnchanged) {
			delete(have, pool)
		}
	}
}

func (u *clusterUpdate) poolCounts(ctx context.Context, state clusterModel) (want, have map[string]int, diags diag.Diagnostics) {
	want, d := clusterPoolsFromModel(ctx, u.plan.NodePool)
	diags.Append(d...)
	have, d = clusterPoolsFromModel(ctx, state.NodePool)
	diags.Append(d...)
	if u.hasSavedPlanBase() {
		prior, d := clusterPoolsFromModel(ctx, u.prior.NodePool)
		diags.Append(d...)
		for pool, count := range want {
			if before, known := prior[pool]; known && before == count {
				delete(want, pool)
			}
		}
	}
	if diags.HasError() {
		return nil, nil, diags
	}
	for pool := range want {
		if _, known := have[pool]; known {
			continue
		}
		settled, ok := u.r.settledCounts(ctx, u.h, &diags)
		if !ok {
			return nil, nil, diags
		}
		// A fresh read supersedes the earlier snapshot for every pool it reports.
		u.discardCarriedCounts(want, have)
		maps.Copy(have, settled)
		return want, have, diags
	}
	u.discardCarriedCounts(want, have)
	return want, have, diags
}
