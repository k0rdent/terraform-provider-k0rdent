package provider

import (
	"context"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

// partialScaleReads is how often the counts are read after a scale that didn't
// settle. The failure can be a read that is refused for only a short time.
const partialScaleReads = 6

func (u *clusterUpdate) recordPartialScale(ctx context.Context) {
	readCtx, cancel := outliveOperation(ctx, time.Minute)
	defer cancel()
	answer := u.h.get(readCtx)
	for reads := 1; reads < partialScaleReads && answer.kind == clusterUnreadable && !answer.refused; reads++ {
		if sleepOrCancel(readCtx, u.r.meta.Wait.pollInterval()) != nil {
			break
		}
		answer = u.h.get(readCtx)
	}
	switch answer.kind {
	case clusterSame:
		if u.storeScaleCounts(ctx, answer.cluster.SettledSizes()) {
			if answer.snapshot().state == k0rdent.ClusterStateUpdating {
				u.resp.Diagnostics.AddWarning("The scale is still running",
					"State records the node counts the platform reported while the scale was running. The next plan reads them again.")
			}
			return
		}
	case clusterGone, clusterUnreadable:
	default:
		// A read of another cluster can't establish this cluster's counts.
		return
	}
	u.resp.Diagnostics.AddWarning("Could not refresh node counts after the scale",
		"The counts in state may be stale. The next plan reads them again.")
}

// Update the counts together and keep the other fields from the update state.
func (u *clusterUpdate) storeScaleCounts(ctx context.Context, counts cluster.SettledSizes) bool {
	state := u.resp.State
	poolPath := path.Root(nameNodePool)
	var pools types.Map
	if state.GetAttribute(ctx, poolPath, &pools).HasError() {
		return false
	}
	for id := range pools.Elements() {
		if count, ok := counts.ByID[id]; ok {
			if state.SetAttribute(ctx, poolPath.AtMapKey(id).AtName(nameNodeCount), count).HasError() {
				return false
			}
		}
	}
	if state.SetAttribute(ctx, path.Root(nameNodeCount), counts.Total).HasError() {
		return false
	}
	return !u.resp.State.Set(ctx, state.Raw).HasError()
}
