package provider

import (
	"cmp"
	"context"
	"errors"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework/resource"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

var (
	_ resource.Resource                   = (*clusterResource)(nil)
	_ resource.ResourceWithConfigure      = (*clusterResource)(nil)
	_ resource.ResourceWithImportState    = (*clusterResource)(nil)
	_ resource.ResourceWithIdentity       = (*clusterResource)(nil)
	_ resource.ResourceWithModifyPlan     = (*clusterResource)(nil)
	_ resource.ResourceWithUpgradeState   = (*clusterResource)(nil)
	_ resource.ResourceWithMoveState      = (*clusterResource)(nil)
	_ resource.ResourceWithValidateConfig = (*clusterResource)(nil)
)

func newClusterResource() resource.Resource {
	r := &clusterResource{}
	r.kind = func() scopedOps[clusterModel, k0rdent.Cluster] {
		return scopedOps[clusterModel, k0rdent.Cluster]{meta: r.meta, states: clusterStates}
	}
	return r
}

func (r *clusterResource) MoveState(context.Context) []resource.StateMover {
	return stateHistories[clusterResourceSuffix].movers()
}

func (r *clusterResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	defer r.names().plan(ctx, req, resp, seenCreate{})
	defer r.meta.guardAdoptionPlan(ctx, req, resp)
	ctx = withClusterPlanRead(ctx)
	ctx = withPoolCatalogPlanRead(ctx)
	defer guardPlan(ctx, r, clusterTenantState, req, resp)
	defer r.planConfiguredPoolMetadata(ctx, req, resp)
	modifyScopePlan(ctx, r.meta, req, resp)
	planOneAddress(ctx, req, resp, r.meta, projectScoped(clusterResourceSuffix))
	planExplicitID(ctx, req, resp, r.meta, clusterResourceSuffix)
	notePendingVPCOwner(ctx, r.meta, req, resp)
	if !resp.Plan.Raw.IsNull() && isAdoptOnly(ctx, req.Config) {
		r.planAdoptOnly(ctx, req, resp)
		return
	}
	planUnconfiguredClusterMetadata(ctx, req, resp)
	planClusterCreateDefaults(ctx, req, resp)
	planTaintsRemovedWithNodePool(ctx, req, resp)
	refuseClusterTypeRegionMove(ctx, resp.Plan, &resp.Diagnostics, nameCluster)
	// The order of these calls and the no-op check matters: docs/design/cluster-resource.md.
	planNoChangeOverUnreadAttributes(req, resp)
	planTagsAll(ctx, r.meta, req, resp)
	if resp.Diagnostics.HasError() {
		return
	}
	checkConfiguredKeys(ctx, req, &resp.Diagnostics)
	planNoUsersWhenLeftOut(ctx, req, resp)
	warnUnrecordedSSHAccess(ctx, req, resp)
	replaceOnChangedKeys(ctx, req, resp)

	uid := heldUID(ctx, req.Private)
	record := loadCreateRecord(ctx, req.Private, uid)
	record = planClusterDestroy(ctx, req, resp, record)

	_, pendingReceipt := clusterReceiptRotationKey.get(ctx, req.Private)
	if req.State.Raw.IsNull() || req.Plan.Raw.IsNull() {
		if req.State.Raw.IsNull() && !resp.Plan.Raw.IsNull() {
			r.planCreatePoolMetadata(ctx, req.Config, resp)
			planNewClusterReceipt(ctx, req.Config, resp, pendingReceipt)
		}
		return
	}
	keepManagedPoolMetadata(ctx, req.State, resp)
	r.planClusterRecovery(ctx, req, resp, uid, record)
	planCreateTokenTag(ctx, req, resp, record)
	intent := r.planClusterVersionIntent(ctx, req, resp)
	r.warnRunningScale(ctx, req, resp)
	// resp.Plan, not req.Plan: the scope has just been resolved into it.
	if sameButOptIn(resp.Plan.Raw, req.State.Raw) && !pendingReceipt {
		warnClusterVersionDrift(ctx, req, resp, intent)
		return
	}
	planSettledState(ctx, clusterStates.settle, req, resp)
	planClusterReceipt(ctx, req, resp, pendingReceipt)
	planClusterPoolReadback(ctx, req, resp, intent)
	r.planVersionChange(ctx, req, resp, intent)
	r.warnEmptyPoolScale(ctx, req, resp)
}

func planClusterDestroy(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, record createRecord) createRecord {
	replaced, _ := clusterReplacedKey.get(ctx, req.Private)
	if !replaced && !req.State.Raw.IsNull() && (req.Plan.Raw.IsNull() || len(resp.RequiresReplace) > 0) {
		warnOnBusyDestroy(ctx, req.State, record, &resp.Diagnostics)
	}
	if req.Plan.Raw.IsNull() && record.failed() {
		record.forgetFailure()
		resp.Diagnostics.Append(record.save(ctx, resp.Private)...)
	}
	return record
}

func (r *clusterResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	r.scopedResource.ImportState(ctx, req, resp)
	if resp.Diagnostics.HasError() || r.meta == nil {
		return
	}
	var state clusterModel
	resp.Diagnostics.Append(resp.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	target, ok := resolveScope(r.meta, state.Region, state.Project, &resp.Diagnostics)
	if !ok {
		return
	}
	h := heldCluster{r.meta.Client, target, state.ID.ValueString(), ""}
	if answer := h.get(ctx); answer.accepted() {
		if answer.cluster.Id != h.id || answer.uid == "" {
			resp.Diagnostics.AddError("Cannot import a cluster without a matching ID and UID", errMissingProof.Error())
			return
		}
		pinCreate(ctx, resp.Private, answer.uid, createTokenOf(&answer.cluster.Tags), ownershipReceipt(&answer.cluster.Tags), &resp.Diagnostics)
		resp.Diagnostics.Append(importingKey.clear(ctx, resp.Private)...)
		recordClusterOwnership(ctx, &resp.State, resp.Private, ownershipReceipt(&answer.cluster.Tags), &resp.Diagnostics)
	}
}

func (r *clusterResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State)
	var state clusterModel
	ctx, cancel, target, ok := scopedOps[clusterModel, k0rdent.Cluster]{meta: r.meta, states: clusterStates}.begin(ctx, scopedOperation{get: req.State.Get, limit: timeouts.Value.Delete}, &state, &resp.Diagnostics)
	if !ok {
		return
	}
	defer cancel()
	// Terraform discards prior private data when it plans a tainted replacement.
	// The prior attributes still describe the instance being deleted.
	h := heldCluster{r.meta.Client, target, state.ID.ValueString(), cmp.Or(heldUID(ctx, req.Private), state.UID.ValueString())}
	if r.names().stops(ctx, req, &resp.Diagnostics) {
		return
	}
	done, ours := r.meta.startDelete(ctx, nameCluster, deleteIdentity{id: h.id, uid: h.uid}, req, resp)
	defer done()
	if !ours {
		return
	}
	record := loadCreateRecord(ctx, req.Private, h.uid)
	receipt, _ := ownershipReceiptKey.get(ctx, req.Private)
	digest := cmp.Or(receiptDigest(receipt), state.CreateReceiptDigest.ValueString())
	p := clusterPin(ctx, req.Private, h, state)
	ctx = clusterDeleteContext(ctx, h, p, record)
	if p.claimable() {
		ctx = withHandoff(ctx, r.meta, derivedIDScope{target, clusterResourceSuffix}, h.id)
	}
	d := &clusterDelete{r: r, h: h, onBusy: destroyBusyOf(state.OnDestroyBusy), keep: record.recoversUnattended(state.OnCreateTimeout),
		mark: record, digest: digest, diags: &resp.Diagnostics}
	d.destroy(ctx)
}

func clusterDeleteContext(ctx context.Context, h heldCluster, p *objectPin, record createRecord) context.Context {
	return withPermit(ctx, func(ctx context.Context) error {
		return verifyLive(ctx, p, h.reader("prewrite"), func(c cluster.Observation) error {
			if record.failed() && !record.matches(snapshotOfCluster(c)) {
				return errMissingProof
			}
			return nil
		})
	})
}

func (d *clusterDelete) destroy(ctx context.Context) {
	r, h, diags := d.r, d.h, d.diags
	path, err := deleteRequestPath(k0rdent.NewDeleteClusterRequest(deleteRequestOrigin(r.meta.Endpoint), h.target.region, h.target.project, h.id))
	if err != nil {
		addAPIError(diags, opDeleteCluster, nil, nil, err)
		return
	}
	ctx = watchDeleteAnswers(ctx, path)
	if !d.start(ctx) {
		return
	}
	err = r.waitForDeleted(ctx, h)
	var another anotherObject
	switch {
	case errors.Is(err, errHeldClusterGone):
	case err == nil, errors.As(err, &another):
		clusterStates.reportDeleteWait(diags, err)
	default:
		reportDeleteOutcome(ctx, diags, nameCluster, err, func() { clusterStates.reportDeleteWait(diags, err) })
	}
}
