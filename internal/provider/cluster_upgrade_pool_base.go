package provider

import (
	"context"
	"fmt"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

type upgradePoolBaseKey struct{}

// The saved plan supplies counts for retained pools. During the upgrade only
// this apply's scale requests can advance those counts.
type upgradePoolBase struct {
	counts        map[string]int64
	ids           []string
	initialRef    string
	reachedNewRef bool
	// want contains the planned counts. running identifies the operation in
	// progress at plan time. If it moves a count toward the target, that count
	// becomes the new baseline.
	want    map[string]int64
	running runningOperation
}

func (b *upgradePoolBase) follow(live cluster.Observation) {
	counts := live.SettledSizes().ByID
	for _, id := range b.ids {
		target, planned := b.want[id]
		if current, present := counts[id]; planned && present && b.running.movedPool(live, target, b.counts[id], current) {
			b.counts[id] = current
		}
	}
}

func upgradePoolBaseFrom(ctx context.Context) *upgradePoolBase {
	if base, ok := ctx.Value(upgradePoolBaseKey{}).(*upgradePoolBase); ok {
		return base
	}
	return nil
}

func (b *upgradePoolBase) check(live map[string]int64, scale scaleCheck) error {
	err := b.checkCounts(live, scale)
	if err != nil && b.reachedNewRef {
		return fmt.Errorf("%w. The upgrade already completed to the current version, which the cluster retains", err)
	}
	return err
}

func (b *upgradePoolBase) checkCounts(live map[string]int64, scale scaleCheck) error {
	if err := checkSavedPoolPresence(b.ids, live); err != nil {
		return err
	}
	for _, id := range b.ids {
		if current := live[id]; current != b.counts[id] && !scale.reachedAfterSend(id, current) {
			return staleClusterPool(id)
		}
	}
	return nil
}

func (h heldCluster) readUpgradePools(ctx context.Context, answer clusterAnswer, want map[string]int) clusterAnswer {
	if answer.kind != clusterSame || !upgradeReadOmittedPool(ctx, answer.cluster.SettledSizes().ByID, want) {
		return answer
	}
	if fresh := h.get(ctx); fresh.kind == clusterSame {
		return fresh
	}
	// Keep the binding from the verified read. Its missing count still refuses the change.
	return answer
}

func upgradeReadOmittedPool(ctx context.Context, live map[string]int64, want map[string]int) bool {
	if base := upgradePoolBaseFrom(ctx); base != nil && checkSavedPoolPresence(base.ids, live) != nil {
		return true
	}
	for pool := range want {
		if _, present := live[pool]; !present {
			return true
		}
	}
	return false
}

func (b *upgradePoolBase) recordSize(id string, count int64) bool {
	if _, saved := b.counts[id]; !saved {
		return false
	}
	b.counts[id] = count
	return true
}

func (s scaleCheck) reachedAfterSend(id string, count int64) bool {
	if s.sent != nil && *s.sent {
		for _, pool := range s.request.NodePools {
			if pool.Id == id && int64(pool.NodeCount) == count {
				return true
			}
		}
	}
	return false
}

func checkSavedPoolPresence(ids []string, live map[string]int64) error {
	for _, id := range ids {
		if _, present := live[id]; !present {
			return omittedSavedPool(id)
		}
	}
	return nil
}

func staleClusterPool(pool string) error {
	return staleClusterField(fmt.Sprintf("node pool %q", pool))
}

func staleClusterField(field string) error {
	return fmt.Errorf("the cluster's %s changed since the plan. Plan again before applying this change", field)
}

func checkScaleCounts(ctx context.Context, got cluster.Observation) error {
	check, ok := ctx.Value(scaleRequestKey{}).(scaleCheck)
	if !ok {
		return nil
	}
	counts := got.SettledSizes().ByID
	for _, pool := range check.request.NodePools {
		current, known := counts[pool.Id]
		if target := int64(pool.NodeCount); known && current != target && (target > current) != check.growing {
			return fmt.Errorf("the resize of pool %q changed direction at %d nodes. Check the live pool and plan again", pool.Id, current)
		}
	}
	return nil
}

// A scale can report success without adding nodes. Recheck the growth on the
// same live read that allows the shrink, including before any retry.
func checkGrowthBeforeShrink(ctx context.Context, got cluster.Observation) error {
	check, scaling := ctx.Value(scaleRequestKey{}).(scaleCheck)
	if !scaling || len(check.growBeforeShrink) == 0 {
		return nil
	}
	const advice = "The provider stopped the shrink. Run terraform plan and terraform apply again once the platform can add nodes"
	live := got.SettledSizes().ByID
	for _, pool := range check.growBeforeShrink {
		count, present := live[pool.Id]
		if !present {
			return fmt.Errorf("%w. %s", omittedSavedPool(pool.Id), advice)
		}
		if count < int64(pool.NodeCount) {
			return fmt.Errorf("pool %q has %d nodes after scaling to %d. %s", pool.Id, count, pool.NodeCount, advice)
		}
	}
	return nil
}

type scaleRequestKey struct{}

type scaleCheck struct {
	request          k0rdent.ClusterScaleRequest
	growing          bool
	sent             *bool
	growBeforeShrink []k0rdent.ClusterNodePoolScaleRequest
}

// The permit can find a pool at its planned count after the request was built.
// Returning the remaining targets stops a transport resend of the old body too.
type satisfiedScalePools struct{ remaining k0rdent.ClusterScaleRequest }

func (satisfiedScalePools) Error() string { return "a node pool already has its planned count" }

type omittedSavedPool string

func (id omittedSavedPool) Error() string {
	return staleClusterPool(string(id)).Error() + ". The platform did not report its live count"
}
