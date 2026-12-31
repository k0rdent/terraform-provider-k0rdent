package provider

import (
	"cmp"
	"context"
	"errors"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

var (
	_ resource.Resource                 = (*clusterResource)(nil)
	_ resource.ResourceWithConfigure    = (*clusterResource)(nil)
	_ resource.ResourceWithImportState  = (*clusterResource)(nil)
	_ resource.ResourceWithIdentity     = (*clusterResource)(nil)
	_ resource.ResourceWithModifyPlan   = (*clusterResource)(nil)
	_ resource.ResourceWithUpgradeState = (*clusterResource)(nil)
	_ resource.ResourceWithMoveState    = (*clusterResource)(nil)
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
	defer settleRow(ctx, r.meta, req, resp)
	unmanaged, _ := clusterUnmanagedPoolCountsKey.get(ctx, req.Private)
	rememberChangedPoolCounts(ctx, req, resp, nameNodeCount, unmanaged)
	if planOverEmptyRow(ctx, req, resp) {
		return
	}
	ctx = withClusterPlanRead(ctx)
	ctx = withPoolCatalogPlanRead(ctx)
	if r.planAdoptOnly(ctx, req, resp) {
		return
	}
	var deposed bool
	defer func() {
		guardPlan(ctx, r, clusterTenantState, req, resp)
		warnOnClusterTokenDeletion(ctx, req, resp, deposed)
	}()
	defer r.planConfiguredPoolMetadata(ctx, req, resp)
	modifyScopePlan(ctx, r.meta, req, resp)
	r.planSetAside(ctx, req, resp)
	deposed = req.Plan.Raw.IsNull() && plannedDeposedDelete(ctx, resp.Private)
	warnLateReplacementPoolCounts(ctx, req, resp, nameNodeCount)
	refuseForcedPoolCounts(ctx, r.meta, req, resp, nameNodeCount)
	planOneAddress(ctx, req, resp, r.meta, projectScoped(clusterResourceSuffix))
	notePendingVPCOwner(ctx, r.meta, req, resp)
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
	// A refused plan sends no request, so this comes after the checks.
	seen := r.found(ctx, req, resp)
	r.names().plan(ctx, req, resp, seen)
	r.planDoubtful(ctx, req, resp, seen)
	planNoUsersWhenLeftOut(ctx, req, resp)
	warnUnrecordedSSHAccess(ctx, req, resp)
	replaceOnChangedKeys(ctx, req, resp)

	uid := heldUID(ctx, req.Private)
	record := loadCreateRecord(ctx, req.Private, uid)
	hasPriorAndPlan := !req.State.Raw.IsNull() && !req.Plan.Raw.IsNull()
	if hasPriorAndPlan {
		keepManagedPoolMetadata(ctx, req.State, resp)
		// Recovery can require a replacement that deletes the old cluster.
		r.planClusterRecovery(ctx, req, resp, uid, record)
	}
	planClusterDestroy(ctx, req, resp, record)

	if !hasPriorAndPlan {
		if req.State.Raw.IsNull() && !resp.Plan.Raw.IsNull() {
			r.planCreatePoolMetadata(ctx, req.Config, resp)
			r.planTakeoverShrink(ctx, req, resp)
		}
		return
	}
	planCreateTokenTag(ctx, req, resp)
	warnUnreadToken(ctx, req, resp)
	intent := r.planClusterVersionIntent(ctx, req, resp)
	r.warnRunningScale(ctx, req, resp)
	// resp.Plan, not req.Plan: the scope has just been resolved into it.
	if sameButOptIn(resp.Plan.Raw, req.State.Raw) {
		warnClusterVersionDrift(ctx, req, resp, intent)
		return
	}
	planSettledState(ctx, clusterStates.settle, req, resp)
	planClusterPoolReadback(ctx, req, resp, intent)
	planLoweredCeiling(ctx, req, resp)
	r.planVersionChange(ctx, req, resp, intent)
}

func planClusterDestroy(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, record createRecord) {
	if !req.State.Raw.IsNull() && (req.Plan.Raw.IsNull() || len(resp.RequiresReplace) > 0) {
		warnOnBusyDestroy(ctx, req.State, record, &resp.Diagnostics)
	}
	warnOnStranded(ctx, req, &resp.Diagnostics)
	resp.Diagnostics.Append(replacesFailedKey.clear(ctx, resp.Private)...)
	switch {
	case !req.Plan.Raw.IsNull():
	case deletesReplaced(ctx) && priorState(ctx, req.State) == failedState:
		// The delete half of a create_before_destroy replacement checks it again.
		resp.Diagnostics.Append(replacesFailedKey.set(ctx, resp.Private, true)...)
	case record.failed():
		record.forgetFailure()
		resp.Diagnostics.Append(record.save(ctx, resp.Private)...)
	}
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
		resp.Diagnostics.Append(recordUID(ctx, resp.Private, answer.uid)...)
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root(ownedTokenDigestAttribute), tokenDigest(createTokenOf(&answer.cluster.Tags)))...)
		resp.Diagnostics.Append(importingKey.clear(ctx, resp.Private)...)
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
	if emptyRow(ctx, state, req.Private) {
		return
	}
	// Terraform discards prior private data when it plans a tainted replacement.
	// The prior attributes still describe the instance being deleted.
	h := heldCluster{r.meta.Client, target, state.ID.ValueString(), cmp.Or(heldUID(ctx, req.Private), state.UID.ValueString())}
	if planned, adopts := adoptOnlyPlanKey.get(ctx, req.Private); adopts {
		r.letGo(ctx, h, planned, req, resp)
		return
	}
	if r.refusesDoubtfulDelete(ctx, h, state, req, resp) || r.names().stops(ctx, req, &resp.Diagnostics) || r.refuseUnprovenDelete(h, resp) || r.refuseStrandedDelete(ctx, h, req, resp) {
		return
	}
	if shrink, planned := plannedShrinkKey.get(ctx, req.Private); planned {
		r.meta.plannedShrinks.keep(placeOf(nameCluster, target, "", h.id), shrink)
	}
	held := deleteIdentity{id: h.id, uid: h.uid, at: placeOf(nameCluster, target, "", h.id)}
	ctx, done, ours := r.meta.startDelete(ctx, nameCluster, held, req, resp)
	defer done()
	if !ours || r.refusesSetAside(ctx, h, state, req, resp) {
		return
	}
	r.destroyHeldCluster(ctx, h, state, req.Private, resp)
}

func (r *clusterResource) destroyHeldCluster(ctx context.Context, h heldCluster, state clusterModel, private privateState, resp *resource.DeleteResponse) {
	record := loadCreateRecord(ctx, private, h.uid)
	token := replacementTokenForDelete(ctx, private, state, record)
	var conflict string
	if token.setAside && token.owned != "" {
		// A retry without refresh can warn from this observation. Older rows
		// without an ownership digest still need their prior digest as evidence.
		token.conflict = &conflict
	}
	ctx = clusterDeleteContext(ctx, h, heldPin(ctx, private, h.target, h.id, h.uid), record, replacesFailed(ctx, private) || deletesUnsure(ctx, state, private), token)
	d := &clusterDelete{r: r, h: h, onBusy: destroyBusyOf(state.OnDestroyBusy), keep: record.recoversUnattended(state.OnCreateTimeout),
		mark: record, token: token, waitOnly: state.State.ValueString() == stateDeleting && record.failed(),
		diags: &resp.Diagnostics, freed: freedCapacity{kind: nameCluster, region: h.target.region, project: h.target.project, amounts: state.freedAmounts(ctx)}}
	d.destroy(ctx)
	if conflict != "" {
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root(tokenDigestAttribute), conflict)...)
	}
}

func replacementTokenForDelete(ctx context.Context, private privateState, state clusterModel, record createRecord) replacementToken {
	plan, replaces := doubtfulPlanKey.get(ctx, private)
	deposed, _ := deposedTokenKey.get(ctx, private)
	if !deposed && (!replaces || plan.Allowed) {
		return replacementToken{}
	}
	configured := plan.TokenDigest
	if deposed {
		configured, _ = deposedConfiguredTokenKey.get(ctx, private)
	}
	return replacementToken{checkTag: true, setAside: plan.SetAside || deposed, configured: configured,
		owned: ownedTokenOf(state, record), sent: record.SentDigest, observed: state.CreateTokenDigest.ValueString()}
}

func clusterDeleteContext(ctx context.Context, h heldCluster, p *objectPin, record createRecord, sawFailed bool, token replacementToken) context.Context {
	return withPermit(ctx, func(ctx context.Context) error {
		return verifyLive(ctx, p, h.reader("prewrite"), func(c cluster.Observation) error {
			if sawFailed && stateString(c.State) != failedState {
				return errClusterRecovered
			}
			if record.failed() && !record.matches(snapshotOfCluster(c)) {
				return errMissingProof
			}
			return token.check(c)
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
	ctx = watchDeleteAnswers(ctx, path, r.meta.Wait.outage())
	if !d.start(ctx) {
		// A delete whose answer was lost can have worked by the next read.
		if deleteReachOf(ctx) != deleteUnsent && !diags.HasError() {
			r.meta.freed.add(d.freed)
		}
		return
	}
	err = r.waitForDeleted(ctx, h)
	var another anotherObject
	gone := err == nil || errors.As(err, &another)
	if gone {
		r.meta.freed.add(d.freed)
	}
	switch {
	case gone:
		clusterStates.reportDeleteWait(ctx, diags, err)
	default:
		reportDeleteOutcome(ctx, diags, nameCluster, err, func() { clusterStates.reportDeleteWait(ctx, diags, err) })
	}
}
