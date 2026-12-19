package provider

import (
	"context"
	"fmt"
	"maps"

	"github.com/hashicorp/terraform-plugin-framework/diag"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

var clusterUnmanagedPoolCountsKey = privateKey[map[string]int64]{"cluster_unmanaged_pool_counts", "the observed counts of unmanaged cluster pools"}

// Refresh keeps unmanaged pools out of node_pool. An empty record certifies
// that a settled refresh found no unmanaged pool with a positive count.
func recordUnmanagedPoolCounts(ctx context.Context, private privateWriter, state clusterModel, live *cluster.Observation) diag.Diagnostics {
	if state.State.ValueString() != settledState || state.NodePool.IsUnknown() {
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

func (u *clusterUpdate) hasSavedPlanBase() bool {
	return u.h.uid != "" && u.ownershipSettled()
}

// Pool membership comes from the saved maps. A member with an unknown count
// still belongs to the map, and an unknown map cannot establish membership.
func (u *clusterUpdate) recordSavedPoolMembership(want, prior, unmanaged map[string]int64) {
	if u.plan.NodePool.IsUnknown() || u.prior.NodePool.IsUnknown() {
		return
	}
	before, planned := u.prior.NodePool.Elements(), u.plan.NodePool.Elements()
	for _, id := range sortedKeys(planned) {
		if _, existed := before[id]; !existed {
			count, known := want[id]
			u.addedPools = append(u.addedPools, savedPoolCount{id: id, count: count, known: known, unmanagedBaseline: unmanaged[id]})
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

func (u *clusterUpdate) checkSavedPoolMembership(counts map[string]int64) error {
	for _, pool := range u.addedPools {
		live, present := counts[pool.id]
		if present && pool.known && live == pool.count {
			continue
		}
		if !u.unmanagedPoolCountsKnown {
			return fmt.Errorf("the cluster's node pool %q changed since the plan or its starting count was not recorded. "+
				"Plan again with refresh enabled (omit -refresh=false) before applying this change", pool.id)
		}
		if live != pool.unmanagedBaseline {
			return staleClusterPool(pool.id)
		}
	}
	for _, pool := range u.removedPools {
		// A live pool with an unrecorded prior count has no verifiable base.
		if live, present := counts[pool.id]; present && (!pool.known || live != pool.count) {
			return staleClusterPool(pool.id)
		}
	}
	return nil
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
