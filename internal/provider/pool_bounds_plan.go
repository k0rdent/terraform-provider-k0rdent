package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// Configuration is the sparse override map. The plan may already have copied
// state into an unknown map, or marked an omitted computed map unknown.
func configuredPoolCounts(ctx context.Context, config tfsdk.Config, countAttr string) (map[string]int64, bool) {
	var pools types.Map
	if config.Raw.IsNull() || config.GetAttribute(ctx, path.Root(nameNodePool), &pools).HasError() || pools.IsUnknown() {
		return nil, false
	}
	counts := make(map[string]int64, len(pools.Elements()))
	for id, value := range pools.Elements() {
		count, ok := poolCount(value, countAttr)
		if !ok {
			return nil, false
		}
		counts[id] = count
	}
	return counts, true
}

func poolCount(value attr.Value, countAttr string) (int64, bool) {
	obj, ok := value.(types.Object)
	if !ok || !hasKnownValue(obj) {
		return 0, false
	}
	count, ok := obj.Attributes()[countAttr].(types.Int64)
	return count.ValueInt64(), ok && hasKnownValue(count)
}

func changedPoolCounts(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, countAttr string, unmanaged map[string]int64) map[string]int64 {
	counts, known := configuredPoolCounts(ctx, req.Config, countAttr)
	if !known || len(counts) == 0 || resp.Diagnostics.HasError() {
		return nil
	}
	var prior types.Map
	if req.State.GetAttribute(ctx, path.Root(nameNodePool), &prior).HasError() || prior.IsUnknown() {
		return nil
	}
	previous := prior.Elements()
	for id, size := range counts {
		if value, exists := previous[id]; exists {
			before, known := poolCount(value, countAttr)
			if !known || before == size {
				delete(counts, id)
			}
		} else if before, observed := unmanaged[id]; observed && before == size {
			delete(counts, id)
		}
	}
	return counts
}

type poolBoundsPlan struct {
	meta      *Meta
	plan      tfsdk.Plan
	config    tfsdk.Config
	countAttr string
}

func (p poolBoundsPlan) checkCreatePoolCounts(ctx context.Context, recovery string, diags *diag.Diagnostics) {
	counts, known := configuredPoolCounts(ctx, p.config, p.countAttr)
	if !known {
		return
	}
	var region, ref types.String
	if p.plan.GetAttribute(ctx, path.Root(nameRegion), &region).HasError() ||
		p.plan.GetAttribute(ctx, path.Root(nameClusterType), &ref).HasError() {
		return
	}
	if source, ok := readPoolCatalog(ctx, p.meta, region, ref); ok {
		source.checkCreate(counts, p.countAttr, recovery, diags)
	}
}

// Core uses a null prior for taint, -replace and a retry with no state.
// An existing object can be claimed on retry, so create bounds are advisory.
func (p poolBoundsPlan) warnExistingCreatePoolCounts(ctx context.Context, diags *diag.Diagnostics) {
	var checked diag.Diagnostics
	p.checkCreatePoolCounts(ctx, replacementPoolBoundsDestroyGuidance, &checked)
	appendAsWarnings(diags, checked)
}

func warnLateReplacementPoolCounts(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, countAttr string) {
	if resp.Plan.Raw.IsNull() || resp.Diagnostics.HasError() || req.Config.Raw.IsNull() {
		return
	}
	// Core drops the prior state and private data for taint, so a tainted
	// replacement looks like a fresh create. The first plan for -replace looks
	// like an update, and Core can discard warnings from the second plan.
	if _, known := configuredPoolCounts(ctx, req.Config, countAttr); !known {
		resp.Diagnostics.AddAttributeWarning(path.Root(nameNodePool), "A pool count is known only at apply",
			"If this plan replaces the object and deletes it first, Terraform can't check the count before deleting it. "+
				"If the count is out of bounds, the old object will already be gone when the create fails. "+
				"Use `create_before_destroy` with a different `id`, or set a count the plan can see.")
	}
}

func (r *instanceGroupResource) planGroupPoolCounts(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, unmanaged map[string]int64) {
	var prior instanceGroupModel
	if resp.Diagnostics.HasError() || req.State.Get(ctx, &prior).HasError() {
		return
	}
	const size = "size"
	update := poolBoundsUpdate{meta: r.meta, req: req, resp: resp, what: instanceGroupTenantState, countAttr: size}
	update.checkChangedPoolCounts(ctx, prior.Region, prior.ClusterTypeResolved, changedPoolCounts(ctx, req, resp, size, unmanaged))
}

type poolBoundsUpdate struct {
	meta      *Meta
	req       resource.ModifyPlanRequest
	resp      *resource.ModifyPlanResponse
	what      tenantState
	countAttr string
}

// A replacement creates every pool from the new type, including omissions
// and counts that match prior state. Return whether to skip in-place checks.
func (p poolBoundsUpdate) checkReplacementPoolCounts(ctx context.Context) bool {
	replacements, known := plannedReplacements(ctx, p.req, p.resp)
	if !known || p.resp.Diagnostics.HasError() {
		return true
	}
	if len(replacements) == 0 {
		return false
	}
	allow := replacementAllowed(ctx, p.req.Config)
	recovery := replacementPoolBoundsDestroyGuidance
	for _, replacement := range replacements {
		if !allow && (p.what.letsThrough == nil || !p.what.letsThrough(ctx, replacement.path, p.req.Private)) {
			return true // the replacement guard will refuse this plan
		}
		if replacement.path.Equal(path.Root(nameClusterType)) {
			recovery = " To destroy this object, first undo the `cluster_type` edit, or run `terraform destroy -refresh=false`."
		}
	}
	check := poolBoundsPlan{meta: p.meta, plan: p.resp.Plan, config: p.req.Config, countAttr: p.countAttr}
	check.checkCreatePoolCounts(ctx, recovery, &p.resp.Diagnostics)
	return true
}

func (p poolBoundsUpdate) checkChangedPoolCounts(ctx context.Context, region, bound types.String, counts map[string]int64) {
	if p.checkReplacementPoolCounts(ctx) || len(counts) == 0 {
		return
	}
	if _, version := refTypeAndVersion(bound.ValueString()); version == "" {
		// A head cannot establish the bounds of an existing pool.
		return
	}
	if source, ok := readPoolCatalog(ctx, p.meta, region, bound); ok {
		if bounds, known := source.bounds(); known {
			var found diag.Diagnostics
			bounds.check(counts, p.countAttr, "", &found)
			refuseAtApply(ctx, p.what.noun, p.req, p.resp, found)
		}
	}
}

func (r *clusterResource) checkClusterPoolCounts(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, prior clusterModel) {
	update := poolBoundsUpdate{meta: r.meta, req: req, resp: resp, what: clusterTenantState, countAttr: nameNodeCount}
	update.checkChangedPoolCounts(ctx, prior.Region, prior.ClusterTypeResolved, changedClusterPoolCounts(ctx, req, resp))
}

func changedClusterPoolCounts(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) map[string]int64 {
	unmanaged, _ := clusterUnmanagedPoolCountsKey.get(ctx, req.Private)
	return changedPoolCounts(ctx, req, resp, nameNodeCount, unmanaged)
}

// Terraform plans a forced replacement as an update first, and that plan's
// state is gone in the second one. This tells it which pool counts are new.
var changedPoolCountsKey = privateKey[map[string]int64]{"changed_pool_counts", "the changed pool counts"}

func rememberChangedPoolCounts(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, countAttr string, unmanaged map[string]int64) {
	if req.State.Raw.IsNull() || req.Plan.Raw.IsNull() {
		return
	}
	if changed := changedPoolCounts(ctx, req, resp, countAttr, unmanaged); len(changed) != 0 {
		resp.Diagnostics.Append(changedPoolCountsKey.set(ctx, resp.Private, changed)...)
		return
	}
	resp.Diagnostics.Append(changedPoolCountsKey.clear(ctx, resp.Private)...)
}

// refuseForcedPoolCounts refuses `-replace` or `replace_triggered_by` next to
// a new pool count the create can't have. The delete would come first.
func refuseForcedPoolCounts(ctx context.Context, meta *Meta, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, countAttr string) {
	changed, _ := changedPoolCountsKey.get(ctx, req.Private)
	if !req.State.Raw.IsNull() || resp.Plan.Raw.IsNull() || len(changed) == 0 {
		return
	}
	resp.Diagnostics.Append(changedPoolCountsKey.clear(ctx, resp.Private)...)
	var region, ref types.String
	if resp.Plan.GetAttribute(ctx, path.Root(nameRegion), &region).HasError() || resp.Plan.GetAttribute(ctx, path.Root(nameClusterType), &ref).HasError() {
		return
	}
	if source, ok := readPoolCatalog(ctx, meta, region, ref); ok {
		if bounds, known := source.bounds(); known {
			bounds.check(changed, countAttr, " This plan replaces the object, so it was refused and nothing was sent.", &resp.Diagnostics)
		}
	}
}
