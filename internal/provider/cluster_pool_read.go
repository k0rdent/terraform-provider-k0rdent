package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

const opReadCluster = "read the cluster"

func (r *clusterResource) settledCounts(ctx context.Context, h heldCluster, diags *diag.Diagnostics) (map[string]int, bool) {
	return nodeCountsOf(ctx, h.get(ctx), diags)
}

func nodeCountsOf(ctx context.Context, a clusterAnswer, diags *diag.Diagnostics) (map[string]int, bool) {
	switch a.kind {
	case clusterGone, clusterUnreadable:
		addAPIError(diags, opReadCluster, a.response, a.raw, a.transport)
		return nil, false
	case clusterAnother, clusterNoUID:
		diags.AddError("Could not confirm the cluster's identity", a.identityError(ctx, "node count read").Error())
		return nil, false
	}
	observed := a.cluster.SettledSizes().ByID
	counts := make(map[string]int, len(observed))
	for id, total := range observed {
		count, ok := clusterPoolSizeForWrite(id, total, diags)
		if !ok {
			return nil, false
		}
		counts[id] = count
	}
	return counts, true
}

// warnRunningScale reports a scale that a plan leaves running. State holds the
// settled count, so a pool set back to it shows no change while the platform
// still moves to the other size. A plan for an unfinished create already waits.
// Terraform doesn't tell the provider about -replace, so the text allows for it.
func (r *clusterResource) warnRunningScale(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if priorState(ctx, req.State) != updatingState || createUnsettled(ctx, req.Private) ||
		len(resp.RequiresReplace) != 0 || resp.Diagnostics.HasError() {
		return
	}
	var planned types.Map
	resp.Diagnostics.Append(resp.Plan.GetAttribute(ctx, path.Root(nameNodePool), &planned)...)
	want, diags := clusterPoolSizes(ctx, planned)
	resp.Diagnostics.Append(diags...)
	replaced, known := plannedReplacements(ctx, req, resp)
	target, id, ok := plannedTarget(ctx, r.meta, tfsdk.Plan(req.State))
	if !known || len(replaced) != 0 || !ok || len(want) == 0 || resp.Diagnostics.HasError() {
		return
	}
	a := readClusterForWarning(ctx, heldCluster{r.meta.Client, target, id, heldUID(ctx, req.Private)})
	if !a.accepted() {
		return
	}
	warnPoolsLeftScaling(a.cluster.NodePools, want, &resp.Diagnostics)
}

// warnPoolsLeftScaling warns about each pool that is configured for the size it
// has now while the platform moves it to another.
func warnPoolsLeftScaling(pools []cluster.Pool, want map[string]int64, diags *diag.Diagnostics) {
	for _, pool := range pools {
		size, configured := want[pool.Id]
		if !configured || pool.TargetNodeCount == nil || size != pool.NodeCount || size == *pool.TargetNodeCount {
			continue
		}
		diags.AddAttributeWarning(path.Root(nameNodePool).AtMapKey(pool.Id), fmt.Sprintf("Pool %q is still being scaled", pool.Id),
			fmt.Sprintf("The platform is still scaling this pool from %d to %d nodes. The configured count is %d, which "+
				"is the count before that scale. Unless this plan replaces the cluster, it sends nothing for the pool and "+
				"the scale keeps running. Wait for the scale to finish, then plan again. To stop it instead, run the `%s` action, %s.",
				pool.NodeCount, *pool.TargetNodeCount, size, ResourceName(clusterCancelOperationActionSuffix), actionsNeedTerraform))
	}
}
