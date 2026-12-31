package provider

import (
	"context"
	"maps"
	"slices"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

func (r *clusterResource) warnTakeoverRemovals(ctx context.Context, p *plannedCreate, got *cluster.Observation, diags *diag.Diagnostics) {
	var decoded diag.Diagnostics
	want := decodeModel[clusterModel](ctx, p.plan.Get, &decoded)
	if decoded.HasError() {
		return
	}
	if !stillSettling(clusterReadStates, *got) {
		r.warnPlannedTakeoverSSHUsers(ctx, p, got.Id, diags)
	}
	want, decoded = r.claimUpdatePlan(ctx, want)
	if decoded.HasError() {
		return
	}
	prior := want
	prior.NodePool = clusterModel{}.NodePool
	have, ds := clusterObservationStateFrom(ctx, *got, prior, r.meta.defaultTags())
	if !ds.HasError() {
		warnTakeoverTags(ctx, p, nameCluster, got.Id, want.metadata(), have.metadata(), diags)
		at := path.Root(nameSecurityGroups)
		if explicitTakeoverValue(ctx, p, at) && securityGroupsChanged(want, have) {
			held, oldDiags := optionalStringList(ctx, have.SecurityGroups)
			sent, newDiags := optionalStringList(ctx, want.SecurityGroups)
			if !oldDiags.HasError() && !newDiags.HasError() {
				warnTakeoverRemoval(diags, at, nameSecurityGroups, nameCluster, got.Id,
					removedTakeoverEntries(derefOrNil(held), derefOrNil(sent)))
			}
		}
	}
	warnTakeoverPoolRemovals(ctx, p, *got, diags)
}

func (r *clusterResource) warnPlannedTakeoverSSHUsers(ctx context.Context, p *plannedCreate, id string, diags *diag.Diagnostics) {
	var configured types.Set
	if p.config.GetAttribute(ctx, path.Root(nameSSHAccess), &configured).HasError() || !configured.IsNull() {
		return
	}
	if target, _, ok := plannedTarget(ctx, r.meta, p.plan); ok {
		users, reported, _ := r.readSSHAccess(ctx, target, id, configured)
		if reported {
			warnKeptTakeoverSSHUsers(ctx, users, diags)
		}
	}
}

func warnTakeoverPoolRemovals(ctx context.Context, p *plannedCreate, got cluster.Observation, diags *diag.Diagnostics) {
	want, ds := configuredPoolMetadata(ctx, p.config)
	if ds.HasError() {
		return
	}
	updates, _ := poolMetadataUpdates(want, got)
	pools := livePools(got)
	for _, update := range updates {
		at := path.Root(nameNodePool).AtMapKey(update.Id)
		field := nameNodePool + "." + update.Id + "."
		have := pools[update.Id]
		if labels := at.AtName(nameLabels); update.Labels != nil && explicitTakeoverValue(ctx, p, labels) {
			warnTakeoverRemoval(diags, labels, field+nameLabels, nameCluster, got.Id,
				removedTakeoverEntries(slices.Collect(maps.Keys(derefMap(have.Labels))), slices.Collect(maps.Keys(*update.Labels))))
		}
		if taints := at.AtName(nameTaints); update.Taints != nil && explicitTakeoverValue(ctx, p, taints) {
			warnTakeoverRemoval(diags, taints, field+nameTaints, nameCluster, got.Id,
				removedTakeoverEntries(takeoverTaintKeys(have.Taints), takeoverTaintKeys(update.Taints)))
		}
	}
}
