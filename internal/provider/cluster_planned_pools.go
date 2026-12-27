package provider

import (
	"context"
	"errors"
	"fmt"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

// checkPlannedPools compares every pool the plan resizes with the count the
// plan started from. The write permit calls it on the last read before each
// write, so no change that landed since the plan is taken for that count, and a
// plan that showed growth never removes nodes. The operation that already ran at
// the plan may have taken a pool part of the way. That count is then one the
// apply goes on from, also once its own writes have run other operations.
//
// A takeover has no row to start from. It starts from the counts it read when
// it found the cluster, so it sends a lower count too, and still refuses a pool
// that somebody resizes in the meantime.
func (u *clusterUpdate) checkPlannedPools(ctx context.Context, live cluster.Observation) error {
	want, diags := clusterPoolSizes(ctx, u.plan.NodePool)
	prior, more := clusterPoolSizes(ctx, u.prior.NodePool)
	if u.claim != nil {
		prior = u.claimedCounts
	}
	if diags.HasError() || more.HasError() {
		return errors.New("could not read the planned node counts. Plan again")
	}
	counts := live.SettledSizes().ByID
	for _, id := range sortedKeys(want) {
		if current, known := counts[id]; known && !u.onPlannedWay(live, id, want[id], prior, current) {
			return staleClusterPool(id)
		}
	}
	return nil
}

func (u *clusterUpdate) onPlannedWay(live cluster.Observation, id string, target int64, prior map[string]int64, current int64) bool {
	before, recorded := prior[id]
	switch {
	case current == target || current == before:
		return true
	case !recorded:
		// checkSavedPoolMembership has the count for a pool the plan adds. Without
		// one, nothing shows that the plan meant to remove nodes.
		return u.hasSavedPlanBase() || current < target
	case before == target:
		// Another size is drift. A settled cluster's update leaves it alone. An
		// upgrade that follows a stopped create would scale it back.
		return u.hasSavedPlanBase()
	}
	return u.landedOnPlannedWay(live, id, target, before, current)
}

// landedOnPlannedWay reports a count that the operation running at the plan
// left between the pool's first count and the planned one, and remembers it.
func (u *clusterUpdate) landedOnPlannedWay(live cluster.Observation, id string, target, before, current int64) bool {
	if landed, moved := u.landedPools[id]; moved && current == landed {
		return true
	}
	if !u.running.movedPool(live, target, before, current) {
		return false
	}
	u.rememberLanded(id, current)
	return true
}

// leftByStoppedOperation reports a count that the operation running at the plan
// left a pool at, for a pool the plan takes out of `node_pool`. The apply
// sends nothing for such a pool, so any count will do.
func (u *clusterUpdate) leftByStoppedOperation(live cluster.Observation, id string, current int64) bool {
	if landed, moved := u.landedPools[id]; moved && current == landed {
		return true
	}
	if !u.running.isLastOf(live) {
		return false
	}
	u.rememberLanded(id, current)
	return true
}

func (u *clusterUpdate) rememberLanded(id string, count int64) {
	if u.landedPools == nil {
		u.landedPools = map[string]int64{}
	}
	u.landedPools[id] = count
}

// checkSavedPoolMembership compares the pools that join or leave `node_pool`
// with the counts the plan read for them.
func (u *clusterUpdate) checkSavedPoolMembership(observed cluster.Observation) error {
	counts := observed.SettledSizes().ByID
	for _, pool := range u.addedPools {
		live, present := counts[pool.id]
		if present && pool.known && live == pool.count {
			continue
		}
		if !u.unmanagedPoolCountsKnown {
			return fmt.Errorf("the cluster's node pool %q changed since the plan, or the plan has no starting count for it. "+
				"Plan again once the cluster is `active`. A plan made with `-refresh=false` can lack the count", pool.id)
		}
		moved := u.landedOnPlannedWay(observed, pool.id, pool.count, pool.unmanagedBaseline, live)
		if live != pool.unmanagedBaseline && !moved {
			return staleClusterPool(pool.id)
		}
	}
	for _, pool := range u.removedPools {
		// A live pool with an unrecorded prior count has no verifiable base.
		if live, present := counts[pool.id]; present && (!pool.known || live != pool.count && !u.leftByStoppedOperation(observed, pool.id, live)) {
			return staleClusterPool(pool.id)
		}
	}
	return nil
}
