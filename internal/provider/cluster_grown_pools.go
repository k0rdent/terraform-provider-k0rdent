package provider

import (
	"context"
	"fmt"
	"slices"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// confirmGrownPools fails an update whose growth the platform accepted but
// doesn't show once the cluster has settled. The apply would otherwise record
// the planned count over the platform's. State gets the count the platform
// reports, or the earlier one for an omitted pool, so the next plan offers the
// growth again.
func (u *clusterUpdate) confirmGrownPools(ctx context.Context, next *clusterModel) diag.Diagnostics {
	if !u.queued || next.State.ValueString() != settledState {
		return nil
	}
	want, before, diags := u.plannedGrowth(ctx)
	if diags.HasError() {
		return diags
	}
	if len(ungrownPools(want, u.confirmedPoolCounts)) != 0 {
		// One read can leave out a pool that the next one reports.
		u.observeRecoveryAnswer(u.h.get(ctx))
	}
	for _, id := range ungrownPools(want, u.confirmedPoolCounts) {
		live, reported := u.confirmedPoolCounts[id]
		shows := fmt.Sprintf("reports %d node(s) in", live)
		if !reported {
			shows, live = "doesn't list", before[id]
		}
		detail := fmt.Sprintf("The platform accepted the change to %d node(s) and finished it, but it %s pool %q. "+
			"State records %d, so the next plan shows the change again.", want[id], shows, id, live)
		if before[id] == 0 {
			detail += " Growing a pool from zero needs a platform with API v1.3.2 or later."
		}
		diags.AddAttributeError(path.Root(nameNodePool).AtMapKey(id), "The node pool didn't grow", detail)
		diags.Append(setPoolCount(ctx, next, id, live)...)
	}
	return diags
}

// plannedGrowth is the target of each pool this update grows, with the counts
// state had. Where state has a pool without its count, only a sent scale
// request says that the pool grows.
func (u *clusterUpdate) plannedGrowth(ctx context.Context) (want, before map[string]int64, diags diag.Diagnostics) {
	planned, diags := clusterPoolSizes(ctx, u.plan.NodePool)
	before, d := clusterPoolSizes(ctx, u.prior.NodePool)
	diags.Append(d...)
	held := u.prior.NodePool.Elements()
	want = map[string]int64{}
	for id, count := range planned {
		_, counted := before[id]
		if _, uncounted := held[id]; count > before[id] && (counted || !uncounted) {
			want[id] = count
		}
	}
	for _, pool := range u.scaledUp {
		want[pool.Id] = int64(pool.NodeCount)
	}
	return want, before, diags
}

// ungrownPools returns pools with fewer nodes than requested and pools missing
// from the platform response.
func ungrownPools(want, live map[string]int64) []string {
	return slices.DeleteFunc(sortedKeys(want), func(id string) bool {
		have, reported := live[id]
		return reported && have >= want[id]
	})
}

func setPoolCount(ctx context.Context, m *clusterModel, id string, count int64) diag.Diagnostics {
	var pools map[string]clusterNodePoolModel
	diags := m.NodePool.ElementsAs(ctx, &pools, false)
	pool, held := pools[id]
	if diags.HasError() || !held {
		return diags
	}
	pool.NodeCount = types.Int64Value(count)
	pools[id] = pool
	updated, d := types.MapValueFrom(ctx, m.NodePool.ElementType(ctx), pools)
	if diags.Append(d...); !diags.HasError() {
		m.NodePool = updated
	}
	return diags
}
