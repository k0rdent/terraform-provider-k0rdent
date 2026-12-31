package provider

import (
	"context"
	"errors"
	"fmt"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

// checkPlannedPools compares each pool being resized with its starting count
// in the plan. The write permit runs this check on the last read before each
// write to prevent planned growth from removing nodes. If the operation
// running at plan time moved a pool toward its target, apply uses that
// intermediate count as its new baseline, even after
// starting other operations.
//
// Adoption starts without a state row, so the provider uses the counts it
// observed when it found the cluster. It can request a smaller size but must
// recheck those counts before writing.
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

// landedOnPlannedWay reports whether the operation running at plan time moved
// the pool toward its target. It remembers the new count for later checks.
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

// leftByStoppedOperation reports whether the current count can be attributed
// to the operation running at plan time. For a pool leaving `node_pool`, any
// count from that operation is acceptable because apply sends no size for it.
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
		if !pool.baselineKnown {
			return unrecordedPoolError(pool, live, present)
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

// unrecordedPoolError refuses a joining pool that has no earlier count to
// check the live one against.
func unrecordedPoolError(pool savedPoolCount, live int64, present bool) error {
	if present && pool.known && live > pool.count {
		return fmt.Errorf("node pool %q has %d nodes and the plan sets %d, which removes nodes. The state has no earlier count for this pool, "+
			"so the plan can't be checked against it. To keep the nodes, set `node_count` to %d. To remove them, plan again without "+
			"`-refresh=false` once the cluster is `active`, then apply", pool.id, live, pool.count, live)
	}
	return fmt.Errorf("the cluster's node pool %q changed since the plan, or the plan has no starting count for it. "+
		"Plan again once the cluster is `active`. A plan made with `-refresh=false` can lack the count", pool.id)
}
