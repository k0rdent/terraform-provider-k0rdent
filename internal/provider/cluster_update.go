package provider

import (
	"cmp"
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

func (r *clusterResource) prepareUpdate(ctx context.Context, req *resource.UpdateRequest, resp *resource.UpdateResponse) (*clusterUpdate, context.Context) {
	plan, state := decodeChange[clusterModel](ctx, req.Plan, req.State, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return nil, ctx
	}
	target, ok := resolveScope(r.meta, state.Region, state.Project, &resp.Diagnostics)
	if !ok {
		return nil, ctx
	}
	held := cmp.Or(heldUID(ctx, req.Private), state.UID.ValueString())
	h := heldCluster{r.meta.Client, target, state.ID.ValueString(), held}
	if plan.AdoptOnly.ValueBool() {
		h.confirmAdoption(ctx, req, resp, plan, state)
		return nil, ctx
	}
	if createUnsettled(ctx, req.Private) && state.State.ValueString() == stateDeleting {
		refuseCreateTeardown(&resp.Diagnostics)
		return nil, ctx
	}
	if refuseUncheckedKeys(ctx, req.Private, &resp.Diagnostics) {
		return nil, ctx
	}
	record := loadCreateRecord(ctx, req.Private, held)
	u := &clusterUpdate{
		r: r, req: req, resp: resp,
		h:    h,
		plan: plan, prior: state, state: state, observed: state,
		// Preflight replaces req.State with a live observation. Capture the planned edit first.
		mixed:  !onlyResume(req.Plan.Raw, req.State.Raw),
		built:  markedBuilt(ctx, req.Private, h.uid),
		record: record, loaded: record, successExecution: record.executionForSuccess(ctx, req.Private),
		unconfirmed: unconfirmedClusterCreate(state, held) || createUnsettled(ctx, req.Private) && state.State.ValueString() != failedState,
	}
	// The public plan still carries the configured pin. Use the verified
	// binding for this update's version checks and write routing.
	intent, _ := clusterVersionIntentKey.get(ctx, req.Private)
	if intent.keeps(plan.ClusterType.ValueString(), state.ClusterTypeResolved.ValueString()) {
		u.plan.ClusterType = state.ClusterTypeResolved
	}
	u.running = plannedOperation(ctx, req.Private, state)
	u.groupsExecution, _ = clusterGroupsExecutionKey.get(ctx, req.Private)
	u.resendGroups = repairsGroups(ctx, req.Private, state.State, plan.OnFailed)
	u.mixed = u.mixed || u.resendGroups
	u.forgetUnconfigured(ctx)
	if !u.planTokenTag(ctx) {
		return u, ctx
	}
	if u.busySettingOnly(ctx) {
		next := planOverPrior(plan, state)
		if deferred, _ := deferredPoolMetadataKey.get(ctx, req.Private); deferred {
			next.NodePool = state.NodePool
		}
		resp.Diagnostics.Append(resp.State.Set(ctx, &next)...)
		return nil, ctx
	}
	p := heldPin(ctx, req.Private, u.h.target, u.h.id, u.h.uid)
	ctx = u.permit(watchPin(ctx, p), p)
	ctx = u.withResendCheck(ctx)
	return u, ctx
}

// planTokenTag determines whether the update must write the create token tag
// and computes the accompanying tags.
func (u *clusterUpdate) planTokenTag(ctx context.Context) bool {
	u.token, u.retag = u.record.withRow(u.prior.UID, u.prior.CreateTokenDigest).tokenTagStale(ctx, u.req.Config)
	if u.token != "" && u.record.TagDigest == tokenDigest(u.token) {
		u.record.OwnDigest, u.record.SentDigest = u.record.TagDigest, ""
	}
	if !u.retag || !u.plan.TagsAll.IsUnknown() {
		return true
	}
	var diags diag.Diagnostics
	u.plan.TagsAll, diags = u.r.meta.defaultTags().merge(ctx, u.plan.Tags)
	u.resp.Diagnostics.Append(diags...)
	return !u.resp.Diagnostics.HasError()
}

func (u *clusterUpdate) preflight(ctx context.Context) bool {
	_, metadataMayChange, _ := u.plan.metadata().patch(ctx, u.state.metadata())
	if u.state.State.ValueString() == creatingState && !u.unconfirmed && !u.retag && !u.mixed {
		return true
	}
	if metadataMayChange || u.resendGroups || !onlyProviderSettingsChanged(u.plan, u.state) || u.unconfirmed || u.retag {
		if !u.readConfirmed(ctx, true) {
			if u.unconfirmed {
				u.resp.Diagnostics.AddError("Could not finish waiting for the cluster's create", "The confirmation read failed. Plan again with the same configuration after checking ownership.")
			}
			return false
		}
		u.record.observeTag(u.observed.uid, u.remoteToken)
		u.rememberLegacyToken()
		// The read proved the row's UID, which private data can have lost.
		u.resp.Diagnostics.Append(restoreUID(ctx, u.h.uid, u.resp.Private)...)
	}
	u.recordObserved(ctx)
	return true
}

func (u *clusterUpdate) rememberLegacyToken() {
	if u.plan.OwnedCreateTokenDigest.IsUnknown() && u.prior.OwnedCreateTokenDigest.IsNull() && u.record.OwnDigest == "" {
		u.record.OwnDigest = legacyOwnedTokenDigest(u.remoteToken, u.prior.CreateTokenDigest.ValueString())
	}
}

func (r *clusterResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	if sshAccessRecorded(ctx, req.Private) && refuseFixedOmissions(ctx, req, &resp.Diagnostics, path.Root(nameSSHAccess)) {
		return
	}
	if refuseAdoptOnlyReplacement(ctx, req, resp) {
		return // Keep the current row and ignore the planned values.
	}
	defer func() {
		rememberClusterVersionIntent(ctx, req.Plan, req.Private, resp)
	}()
	defer preservePlannedValues(ctx, req.Plan, &resp.State, &resp.Diagnostics)
	defer recordUpdatedOptIn(ctx, r.meta, req, resp)
	defer recordTokenDigest(ctx, resp.Private, &resp.State, &resp.Diagnostics)
	if onlyOptIn(req) {
		return
	}
	ctx = trackSent(ctx)
	defer sentBeforeError(ctx, &resp.Diagnostics)
	u, confirmCtx := r.prepareUpdate(ctx, &req, resp)
	if u == nil {
		return
	}
	defer u.saveRecord(confirmCtx)
	deferred, _ := deferredPoolMetadataKey.get(confirmCtx, req.Private)
	// A saved plan can skip the refresh that marks a v0.1.0 row.
	if deferred || (u.prior.UID.ValueString() == "" && heldUID(confirmCtx, req.Private) != "" && !explicitImport(confirmCtx, req.Private)) {
		defer u.keepPoolMetadataOnRefusal(confirmCtx, deferred)
	}
	defer u.adviseUnwrittenToken(confirmCtx)
	u.executeUpdate(confirmCtx)
}

func (u *clusterUpdate) executeUpdate(ctx context.Context) {
	if u.resp.Diagnostics.HasError() || !u.loadPoolMetadata(ctx) {
		return
	}
	if u.resumesCreate() {
		u.recoverThenUpdate(ctx)
		return
	}
	ctx, cancel := u.updateContext(ctx)
	defer cancel()
	if u.resp.Diagnostics.HasError() || !u.preflight(ctx) || !u.admitChange(ctx, u.req.Private) {
		return
	}
	if resumed, done := u.finishPending(ctx, func() context.Context { return ctx }); !done {
		u.dispatchUpdate(ctx, resumed)
	}
}

// A pending create keeps its create timeout. Once the cluster reads active,
// admission and the remaining edit checks share the update deadline.
func (u *clusterUpdate) recoverThenUpdate(recoveryCtx context.Context) {
	if !u.preflight(recoveryCtx) {
		return
	}
	var ctx context.Context
	var cancel context.CancelFunc
	editContext := func() context.Context {
		if ctx == nil {
			ctx, cancel = u.updateContext(recoveryCtx)
		}
		return ctx
	}
	defer func() {
		if cancel != nil {
			cancel()
		}
	}()
	admissionCtx := recoveryCtx
	if u.state.State.ValueString() == settledState {
		admissionCtx = editContext()
	}
	if u.resp.Diagnostics.HasError() || !u.admitChange(admissionCtx, u.req.Private) {
		return
	}
	if resumed, done := u.finishPending(recoveryCtx, editContext); !done {
		dispatchCtx := editContext()
		if !u.resp.Diagnostics.HasError() {
			u.dispatchUpdate(dispatchCtx, resumed)
		}
	}
}

func (u *clusterUpdate) dispatchUpdate(ctx context.Context, resumed resumable[clusterModel]) {
	if !u.checkRecoveryEdit(ctx) {
		return
	}
	if u.write(ctx, resumed) && u.readback(ctx) && u.retag && u.recoverBeforeToken(ctx, resumed) {
		u.writeToken(ctx)
	}
}

func (u *clusterUpdate) write(ctx context.Context, resumed resumable[clusterModel]) bool {
	if !u.writeChanges(ctx) {
		return false
	}
	if !u.queued && !u.metadataChanged {
		if !u.retag {
			u.sendNothing(ctx, resumed)
			return false
		}
		u.leftFailed = u.state.State.ValueString() == failedState
	}
	return u.awaitWrites(ctx)
}

func (u *clusterUpdate) sendNothing(ctx context.Context, resumed resumable[clusterModel]) {
	if u.plan.OnDestroyBusy.Equal(u.state.OnDestroyBusy) && resumed.finish(ctx, *u.req, u.resp) {
		return
	}
	// Adopting a pool at its current count still needs its computed metadata.
	pools, err := u.plan.NodePool.ToTerraformValue(ctx)
	if err != nil {
		u.resp.Diagnostics.AddError("Could not read the planned node pools", err.Error())
		return
	}
	if pools.IsKnown() && !pools.IsFullyKnown() {
		u.readback(ctx)
		return
	}
	next := planOverPrior(u.plan, u.state)
	u.resp.Diagnostics.Append(u.resp.State.Set(ctx, &next)...)
	// Leaving a pool out of `node_pool` sends nothing but makes it unmanaged.
	// Record that from this apply's read, as refresh would, or the next
	// refresh changes only private state and a refresh-only plan exits 2.
	if u.live.NodePools != nil && !u.resp.Diagnostics.HasError() {
		u.resp.Diagnostics.Append(recordUnmanagedPoolCounts(ctx, u.resp.Private, next, &u.live)...)
	}
}

func (u *clusterUpdate) readback(ctx context.Context) bool {
	r, resp := u.r, u.resp
	prior := recordedOver(ctx, u.plan, &resp.State)
	states := u.updateStates()
	var answer clusterAnswer
	next, found, diags, err := settledRead(ctx, u.plan.State, states.settle,
		func(ctx context.Context) (clusterModel, types.String, bool, diag.Diagnostics) {
			answer = u.h.get(ctx)
			u.observeRecoveryAnswer(answer)
			m, found, ds := r.projectAnswer(ctx, answer, prior, clusterAnswerProjection{phase: "final readback", action: opReadCluster}, resp.Private)
			return m, m.State, found, ds
		},
		func(ctx context.Context) error {
			return r.pollCluster(ctx, u.h, "the cluster to finish updating", u.afterWrites(u.h.reader("update poll")), states)
		})
	resp.Diagnostics.Append(diags...)
	if err != nil {
		addClusterWaitError(&resp.Diagnostics, "The cluster did not settle after the change", changeKeepsRunning, err)
	}
	if resp.Diagnostics.HasError() {
		return false
	}
	if !found {
		resp.Diagnostics.AddError(
			"The cluster disappeared during the update",
			fmt.Sprintf("Reading %q after the change answered 404.", u.h.id),
		)
		return false
	}
	resp.Diagnostics.Append(u.confirmGrownPools(ctx, &next)...)
	resp.Diagnostics.Append(recordUID(ctx, resp.Private, next.uid)...)
	u.record.observeTag(next.uid, next.createToken)
	resp.Diagnostics.Append(resp.State.Set(ctx, &next)...)
	if !resp.Diagnostics.HasError() {
		resp.Diagnostics.Append(recordUnmanagedPoolCounts(ctx, resp.Private, next, answer.cluster)...)
	}
	if u.unconfirmed && next.State.ValueString() == settledState && !resp.Diagnostics.HasError() {
		resp.Diagnostics.Append(u.checkRecoveryEvidence(ctx, next, false)...)
	}
	if deferred, _ := deferredPoolMetadataKey.get(ctx, u.req.Private); deferred && !resp.Diagnostics.HasError() {
		resp.Diagnostics.Append(deferredPoolMetadataKey.clear(ctx, resp.Private)...)
	}
	u.state, u.confirmation = next, answer.snapshot()
	return !resp.Diagnostics.HasError()
}
