package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/listplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func effectiveTaintsAttribute() schema.ListNestedAttribute {
	return schema.ListNestedAttribute{
		Computed:      true,
		PlanModifiers: []planmodifier.List{listplanmodifier.UseNonNullStateForUnknown()},
		MarkdownDescription: "The pool's whole set of taints as the platform's API reports it for the pool, " +
			"including ClusterType defaults the configuration never wrote. Null when the pool has none. " +
			"It isn't read from the cluster's Node objects. A taint a controller or `kubectl` puts on a Node, " +
			"or removes from one, doesn't show here. Read this, not `taints`, for the pool's set.",
		NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
			nameTaintKey:   computedResourceString("Taint key, as the platform reports it for this pool."),
			nameTaintValue: computedResourceString("Taint value. Null for a taint with no value."),
			nameTaintEffect: computedResourceString("What happens to pods that don't tolerate this taint: " +
				"`NoSchedule`, `PreferNoSchedule` or `NoExecute`."),
		}},
	}
}

// configuredPoolWrites is configuredPoolMetadata plus an empty taint set for
// each pool whose written `taints` the configuration removed, with the
// argument, the pool's entry or the whole `node_pool`: the platform keeps a
// set it isn't sent, so removal has to clear it.
func configuredPoolWrites(ctx context.Context, config tfsdk.Config, state tfsdk.State) (map[string]poolMetadata, diag.Diagnostics) {
	writes, diags := configuredPoolMetadata(ctx, config)
	if diags.HasError() || state.Raw.IsNull() || config.Raw.IsNull() {
		return writes, diags
	}
	var configured, prior types.Map
	root := path.Root(nameNodePool)
	diags.Append(config.GetAttribute(ctx, root, &configured)...)
	diags.Append(state.GetAttribute(ctx, root, &prior)...)
	if diags.HasError() || configured.IsUnknown() {
		return writes, diags
	}
	for id, recorded := range prior.Elements() {
		if !removedTaints(configured.Elements()[id], recorded) {
			continue
		}
		if writes == nil {
			writes = map[string]poolMetadata{}
		}
		w := writes[id]
		empty := []k0rdent.NodeTaint{}
		w.taints = &empty
		writes[id] = w
	}
	return writes, diags
}

// removedTaints reports a pool whose configuration leaves out `taints` that
// its prior state recorded as written. A nil configured pool is one whose
// entry, or the whole `node_pool`, the configuration left out.
func removedTaints(configured, recorded attr.Value) bool {
	old, existed := recorded.(types.Object)
	if !existed || !hasKnownValue(old) || !hasKnownValue(old.Attributes()[nameTaints]) {
		return false
	}
	if configured == nil {
		return true
	}
	pool, ok := configured.(types.Object)
	return ok && hasKnownValue(pool) && pool.Attributes()[nameTaints].IsNull()
}

// planTaintsRemovedWithNodePool plans null `taints` and `effective_taints`
// for each pool whose taints were written when the configuration leaves out
// the whole `node_pool`. The map then plans as its prior state, so without
// this the removal would plan nothing and send nothing.
func planTaintsRemovedWithNodePool(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.State.Raw.IsNull() || resp.Plan.Raw.IsNull() || req.Config.Raw.IsNull() {
		return
	}
	var configured, planned types.Map
	root := path.Root(nameNodePool)
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, root, &configured)...)
	resp.Diagnostics.Append(resp.Plan.GetAttribute(ctx, root, &planned)...)
	if resp.Diagnostics.HasError() || !configured.IsNull() || !hasKnownValue(planned) {
		return
	}
	none := types.ListNull(nodeTaintObjectType())
	for _, id := range sortedKeys(planned.Elements()) {
		if removedTaints(nil, planned.Elements()[id]) {
			pool := root.AtMapKey(id)
			resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, pool.AtName(nameTaints), none)...)
			resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, pool.AtName(nameEffectiveTaints), none)...)
		}
	}
}

// planEffectiveTaints plans `effective_taints` for each pool whose taints the
// configuration writes or has just removed: the written set as the platform
// reports it, or none. A pool that never wrote them keeps what refresh read,
// or what the create's ClusterType or an upgrade plans for it.
func planEffectiveTaints(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if resp.Diagnostics.HasError() || resp.Plan.Raw.IsNull() || req.Config.Raw.IsNull() {
		return
	}
	var planned, prior types.Map
	root := path.Root(nameNodePool)
	resp.Diagnostics.Append(resp.Plan.GetAttribute(ctx, root, &planned)...)
	if !req.State.Raw.IsNull() {
		resp.Diagnostics.Append(req.State.GetAttribute(ctx, root, &prior)...)
	}
	if resp.Diagnostics.HasError() {
		return
	}
	for id, value := range planned.Elements() {
		pool, ok := value.(types.Object)
		if !ok || !hasKnownValue(pool) {
			continue
		}
		effective, owned := ownedEffectiveTaints(ctx, pool, prior.Elements()[id], &resp.Diagnostics)
		if owned && !effective.Equal(pool.Attributes()[nameEffectiveTaints]) {
			resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, root.AtMapKey(id).AtName(nameEffectiveTaints), effective)...)
		}
	}
}

// ownedEffectiveTaints is the set a pool will report after the apply sends
// its written taints, or none for removed ones. owned is false for a pool
// whose taints the configuration has never written.
func ownedEffectiveTaints(ctx context.Context, pool types.Object, recorded attr.Value, diags *diag.Diagnostics) (types.List, bool) {
	desired, isList := pool.Attributes()[nameTaints].(types.List)
	switch {
	case !isList:
		return types.List{}, false
	case desired.IsNull():
		return types.ListNull(nodeTaintObjectType()), removedTaints(pool, recorded)
	case !knownThrough(ctx, desired):
		return types.ListUnknown(nodeTaintObjectType()), true
	}
	written, d := poolMetadataOf(ctx, pool.Attributes())
	diags.Append(d...)
	if len(derefOrNil(written.taints)) == 0 {
		return types.ListNull(nodeTaintObjectType()), true
	}
	sorted := sortedTaints(derefOrNil(written.taints))
	list, d := types.ListValueFrom(ctx, nodeTaintObjectType(), nodeTaintsFromAPI(&sorted))
	diags.Append(d...)
	return list, true
}
