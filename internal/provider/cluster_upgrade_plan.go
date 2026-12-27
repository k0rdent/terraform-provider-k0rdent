package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func (r *clusterResource) planVersionChange(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, intent clusterVersionIntent) {
	if warnClusterVersionDrift(ctx, req, resp, intent) {
		var prior clusterModel
		if !req.State.Get(ctx, &prior).HasError() {
			r.checkClusterPoolCounts(ctx, req, resp, prior)
		}
		return
	}
	var configured types.String
	var prior clusterModel
	resp.Diagnostics.Append(resp.Plan.GetAttribute(ctx, path.Root(nameClusterType), &configured)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &prior)...)
	if resp.Diagnostics.HasError() || configured.IsNull() {
		return
	}
	if configured.IsUnknown() {
		markClusterVersionUnknown(ctx, resp)
		markClusterPoolMetadataUnknown(ctx, resp)
		return
	}
	want, bound := configured.ValueString(), boundRef(prior)
	change, refusal := classifyRefChange(want, bound, k0rdent.ClusterState(prior.State.ValueString()))
	if change != refUpgrade && change != refRefused {
		r.checkClusterPoolCounts(ctx, req, resp, prior)
		return
	}
	markClusterVersionUnknown(ctx, resp)
	markClusterPoolMetadataUnknown(ctx, resp)
	r.keepUpgradedPoolMetadata(ctx, req, resp)
	// Another attribute can require replacement even when the version
	// change alone would be handled by the upgrade route.
	update := poolBoundsUpdate{meta: r.meta, req: req, resp: resp, what: clusterTenantState, countAttr: nameNodeCount}
	if update.checkReplacementPoolCounts(ctx) {
		return
	}

	attr := path.Root(nameClusterType)
	if change == refRefused {
		var onFailed types.String
		resp.Diagnostics.Append(resp.Plan.GetAttribute(ctx, path.Root(onFailedAttribute), &onFailed)...)
		waits := waitsOnFailed(onFailed, lastFailed(ctx, req.Private))
		resp.Diagnostics.AddAttributeWarning(attr, versionRefusal, redactDiagnosticText(refusal+refusedAtApply(bound, waits)))
		return
	}
	r.planUpgradeRoute(ctx, prior, req, resp, bound, want)
}

func markClusterVersionUnknown(ctx context.Context, resp *resource.ModifyPlanResponse) {
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("cluster_type_resolved"), types.StringUnknown())...)
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(nameKubernetesVersion), types.StringUnknown())...)
}

func keepManagedPoolMetadata(ctx context.Context, state tfsdk.State, resp *resource.ModifyPlanResponse) {
	var uid types.String
	resp.Diagnostics.Append(state.GetAttribute(ctx, path.Root("uid"), &uid)...)
	// v0.1.0 stored neither a UID nor pool metadata. A plan without a
	// refresh must let the apply read metadata for such a cluster.
	if resp.Diagnostics.HasError() || uid.ValueString() == "" {
		return
	}
	poolsPath := path.Root(nameNodePool)
	var planned, prior types.Map
	resp.Diagnostics.Append(resp.Plan.GetAttribute(ctx, poolsPath, &planned)...)
	resp.Diagnostics.Append(state.GetAttribute(ctx, poolsPath, &prior)...)
	if resp.Diagnostics.HasError() {
		return
	}
	// A null from a managed pool describes its bound version. A new pool
	// has no such observation, and planVersionChange handles a new binding.
	managed := prior.Elements()
	for id, value := range planned.Elements() {
		pool, plannedPool := value.(types.Object)
		old, managedPool := managed[id].(types.Object)
		if !plannedPool || !managedPool || !hasKnownValue(pool) || !hasKnownValue(old) {
			continue
		}
		next, before := pool.Attributes(), old.Attributes()
		for _, name := range []string{nameLabels, nameEffectiveTaints} {
			if next[name].IsUnknown() && before[name].IsNull() {
				resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, poolsPath.AtMapKey(id).AtName(name), before[name])...)
			}
		}
	}
}

// keepUpgradedPoolMetadata plans each pool the cluster has as keeping its
// labels and taints through the upgrade, as the API says from v1.3.2-rc.2:
// "A ClusterType upgrade does not change them." An earlier or unknown API
// version can change them, and a pool state doesn't record has nothing to
// keep, so those stay unknown.
func (r *clusterResource) keepUpgradedPoolMetadata(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if r.meta == nil || !apiReportsPoolMetadata(r.meta.apiVersion) {
		return
	}
	var prior clusterModel
	if req.State.Get(ctx, &prior).HasError() || prior.UID.ValueString() == "" || !hasKnownValue(prior.NodePool) {
		return
	}
	if deferred, _ := deferredPoolMetadataKey.get(ctx, req.Private); deferred {
		return
	}
	poolsPath := path.Root(nameNodePool)
	var planned types.Map
	resp.Diagnostics.Append(resp.Plan.GetAttribute(ctx, poolsPath, &planned)...)
	if resp.Diagnostics.HasError() || !hasKnownValue(planned) {
		return
	}
	recorded := prior.NodePool.Elements()
	for id, value := range planned.Elements() {
		old, kept := recorded[id].(types.Object)
		if pool, ok := value.(types.Object); !ok || !hasKnownValue(pool) || !kept || !hasKnownValue(old) {
			continue
		}
		for _, name := range []string{nameLabels, nameEffectiveTaints} {
			resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, poolsPath.AtMapKey(id).AtName(name), old.Attributes()[name])...)
		}
	}
}

func markClusterPoolMetadataUnknown(ctx context.Context, resp *resource.ModifyPlanResponse) {
	poolsPath := path.Root(nameNodePool)
	var pools types.Map
	resp.Diagnostics.Append(resp.Plan.GetAttribute(ctx, poolsPath, &pools)...)
	if resp.Diagnostics.HasError() {
		return
	}
	for name, pool := range pools.Elements() {
		if pool.IsNull() || pool.IsUnknown() {
			continue
		}
		poolPath := poolsPath.AtMapKey(name)
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, poolPath.AtName(nameLabels), types.MapUnknown(types.StringType))...)
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, poolPath.AtName(nameEffectiveTaints), types.ListUnknown(nodeTaintObjectType()))...)
	}
}
