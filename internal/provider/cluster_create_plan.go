package provider

import (
	"cmp"
	"context"
	"slices"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster/template"
)

func planClusterPoolReadback(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, intent clusterVersionIntent) {
	if inputsChanged(ctx, resp.Plan, req.State, []string{nameNodePool}, &resp.Diagnostics) ||
		bindingMoves(ctx, resp.Plan, req.State, intent, &resp.Diagnostics) {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(nameNodeCount), types.Int64Unknown())...)
	}
	// A change that reads the cluster back can fill metadata deferred by refresh.
	if deferred, _ := deferredPoolMetadataKey.get(ctx, req.Private); deferred {
		markClusterPoolMetadataUnknown(ctx, resp)
	}
}

func planClusterCreateDefaults(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if !req.State.Raw.IsNull() || resp.Plan.Raw.IsNull() || req.Config.Raw.IsNull() {
		return
	}
	groupsPath, storagePath := path.Root(nameSecurityGroups), path.Root(nameStorageCeiling)
	var groups types.List
	var ceiling types.Int64
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, groupsPath, &groups)...)
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, storagePath, &ceiling)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if groups.IsNull() {
		empty := types.ListValueMust(types.StringType, nil)
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, groupsPath, empty)...)
	}
	if ceiling.IsNull() {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, storagePath, ceiling)...)
	}
}

func (r *clusterResource) planCreatePoolMetadata(ctx context.Context, resp *resource.ModifyPlanResponse) {
	if resp.Diagnostics.HasError() {
		return
	}
	var plan clusterModel
	resp.Diagnostics.Append(resp.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	pending := pendingPoolMetadata(plan.NodePool)
	if len(pending) == 0 {
		return
	}
	source, ok := r.createPoolSources(ctx, plan)
	if !ok {
		return
	}
	for _, pool := range source.snapshot.NodePools {
		if fields, ok := pending[pool.Id]; ok {
			fields.fill(ctx, resp, pool)
		}
	}
}

type unknownPoolFields struct {
	labels, taints bool
}

func pendingPoolMetadata(pools types.Map) map[string]unknownPoolFields {
	pending := make(map[string]unknownPoolFields)
	for id, value := range pools.Elements() {
		pool, ok := value.(types.Object)
		if !ok || pool.IsNull() || pool.IsUnknown() {
			continue
		}
		attrs := pool.Attributes()
		fields := unknownPoolFields{labels: attrs[nameLabels].IsUnknown(), taints: attrs[nameTaints].IsUnknown()}
		if fields.labels || fields.taints {
			pending[id] = fields
		}
	}
	return pending
}

func (r *clusterResource) createPoolSources(ctx context.Context, plan clusterModel) (poolCatalog, bool) {
	return readPoolCatalog(ctx, r.meta, plan.Region, plan.ClusterType)
}

func (fields unknownPoolFields) fill(ctx context.Context, resp *resource.ModifyPlanResponse, source template.ClusterTypeNodePool) {
	p := path.Root(nameNodePool).AtMapKey(source.Id)
	if fields.labels && source.LabelsPresent {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, p.AtName(nameLabels), nodeLabelsFromAPI(source.Labels))...)
	}
	if fields.taints && source.TaintsPresent {
		taints := nodeTaintsFromAPI(source.Taints)
		// Cluster reads return taints ordered by key then effect.
		slices.SortFunc(taints, func(a, b nodeTaintModel) int {
			return cmp.Or(cmp.Compare(a.Key.ValueString(), b.Key.ValueString()), cmp.Compare(a.Effect.ValueString(), b.Effect.ValueString()))
		})
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, p.AtName(nameTaints), taints)...)
	}
}

func (r *clusterResource) planAdoptOnly(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if replaced, _ := clusterReplacedKey.get(ctx, req.Private); replaced {
		resp.Diagnostics.AddAttributeError(path.Root("id"), "The cluster has different provenance",
			"The cluster UID changed. Even a matching `create_token` cannot change the UID held in state. No create or delete was sent.")
		return
	}
	r.checkAdoptOnly(ctx, resp.Plan, req.State, req.Config, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	planNoUsersWhenLeftOut(ctx, req, resp)
	planAdoptedCluster(req, resp)
	// Core presents a tainted replacement as a create. An import, in
	// contrast, has a prior row by the time Core asks us to plan it.
	if req.State.Raw.IsNull() || len(resp.RequiresReplace) != 0 {
		resp.Diagnostics.AddError("Adopt-only cannot create or replace a cluster",
			"Adoption requires an untainted state row or an import block. A replacement could delete the cluster first. Setting keep does not clear an existing taint.")
		return
	}
	if createUnsettled(ctx, req.Private) && priorState(ctx, req.State) == stateDeleting {
		planCreateTeardown(ctx, req, resp)
	}
	if priorState(ctx, req.State) == failedState {
		resp.Diagnostics.AddWarning("Adopt-only keeps a failed cluster", "This plan sends no create request. Recording the existing cluster does not repair it.")
	}
}
