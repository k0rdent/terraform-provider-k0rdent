package provider

import (
	"cmp"
	"context"
	"slices"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster/template"
)

func planClusterPoolReadback(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, intent clusterVersionIntent) {
	if poolCountsChange(ctx, resp.Plan, req.State, &resp.Diagnostics) ||
		bindingMoves(ctx, resp.Plan, req.State, intent, &resp.Diagnostics) {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(nameNodeCount), types.Int64Unknown())...)
	}
	// A change that reads the cluster back can fill metadata deferred by refresh.
	if deferred, _ := deferredPoolMetadataKey.get(ctx, req.Private); deferred {
		markClusterPoolMetadataUnknown(ctx, resp)
	}
}

// poolCountsChange reports a plan whose node pools differ from state's in
// their IDs or node counts, or aren't known. Only those can move the
// cluster's total `node_count`. A pool's labels and taints can't.
func poolCountsChange(ctx context.Context, plan tfsdk.Plan, state tfsdk.State, diags *diag.Diagnostics) bool {
	var planned, prior types.Map
	diags.Append(plan.GetAttribute(ctx, path.Root(nameNodePool), &planned)...)
	diags.Append(state.GetAttribute(ctx, path.Root(nameNodePool), &prior)...)
	if diags.HasError() || planned.IsUnknown() || len(planned.Elements()) != len(prior.Elements()) {
		return true
	}
	before := prior.Elements()
	for id, pool := range planned.Elements() {
		if !samePoolCount(pool, before[id]) {
			return true
		}
	}
	return false
}

func samePoolCount(planned, prior attr.Value) bool {
	pool, isPool := planned.(types.Object)
	old, existed := prior.(types.Object)
	if !isPool || !existed || !hasKnownValue(pool) || !hasKnownValue(old) {
		return false
	}
	count := pool.Attributes()[nameNodeCount]
	return hasKnownValue(count) && count.Equal(old.Attributes()[nameNodeCount])
}

// planClusterCreateDefaults plans what a new cluster has when the configuration
// leaves its groups and storage out. A create that may take a cluster over
// leaves them unknown, because the apply keeps the ones that cluster has.
func planClusterCreateDefaults(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if !req.State.Raw.IsNull() || resp.Plan.Raw.IsNull() || req.Config.Raw.IsNull() {
		return
	}
	groupsPath, storagePath := path.Root(nameSecurityGroups), path.Root(nameStorageCeiling)
	var groups types.List
	var ceiling types.Int64
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, groupsPath, &groups)...)
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, storagePath, &ceiling)...)
	takes := mayTakeOver(ctx, req.Config, &resp.Diagnostics)
	if resp.Diagnostics.HasError() || takes {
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

// mayTakeOver reports a configuration that can prove an existing cluster, by a
// value the plan knows or one it doesn't know yet.
func mayTakeOver(ctx context.Context, config tfsdk.Config, ds *diag.Diagnostics) bool {
	return !configuredCreateToken(ctx, config, ds).IsNull() || !configuredAdoptUID(ctx, config, ds).IsNull()
}

func (r *clusterResource) planCreatePoolMetadata(ctx context.Context, config tfsdk.Config, resp *resource.ModifyPlanResponse) {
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
	// A create that may claim an existing cluster keeps that cluster's own
	// sets, and one not pinned to a version may bind to a newer one whose pool
	// has others. Both stay unknown until the apply reads the cluster.
	var d diag.Diagnostics
	if source.pin == "" || mayTakeOver(ctx, config, &d) || d.HasError() {
		return
	}
	// From v1.3.2-rc.2 the catalog leaves out a pool's labels or taints only
	// when it has none, and the new cluster's pool copies that. An earlier
	// API's catalog may not report them at all.
	none := r.meta != nil && apiReportsPoolMetadata(r.meta.apiVersion)
	for _, pool := range source.snapshot.NodePools {
		if fields, ok := pending[pool.Id]; ok {
			fields.absentIsNone = none
			fields.fill(ctx, resp, pool)
		}
	}
}

type unknownPoolFields struct {
	labels, taints bool
	absentIsNone   bool
}

func pendingPoolMetadata(pools types.Map) map[string]unknownPoolFields {
	pending := make(map[string]unknownPoolFields)
	for id, value := range pools.Elements() {
		pool, ok := value.(types.Object)
		if !ok || pool.IsNull() || pool.IsUnknown() {
			continue
		}
		attrs := pool.Attributes()
		fields := unknownPoolFields{labels: attrs[nameLabels].IsUnknown(), taints: attrs[nameEffectiveTaints].IsUnknown()}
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
	if fields.labels && (source.LabelsPresent || fields.absentIsNone) {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, p.AtName(nameLabels), nodeLabelsFromAPI(source.Labels))...)
	}
	if fields.taints && source.TaintsPresent {
		taints := nodeTaintsFromAPI(source.Taints)
		// Cluster reads return taints ordered by key then effect.
		slices.SortFunc(taints, func(a, b nodeTaintModel) int {
			return cmp.Or(cmp.Compare(a.Key.ValueString(), b.Key.ValueString()), cmp.Compare(a.Effect.ValueString(), b.Effect.ValueString()))
		})
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, p.AtName(nameEffectiveTaints), taints)...)
	} else if fields.taints && fields.absentIsNone {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, p.AtName(nameEffectiveTaints), types.ListNull(nodeTaintObjectType()))...)
	}
}

func (r *clusterResource) planAdoptOnly(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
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
