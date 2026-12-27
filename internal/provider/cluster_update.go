package provider

import (
	"cmp"
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

func (r *clusterResource) admitUpdate(ctx context.Context, req *resource.UpdateRequest, resp *resource.UpdateResponse) (u *clusterUpdate, _ context.Context, admitted bool) {
	plan, state := decodeChange[clusterModel](ctx, req.Plan, req.State, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return nil, ctx, false
	}
	target, ok := resolveScope(r.meta, state.Region, state.Project, &resp.Diagnostics)
	if !ok {
		return nil, ctx, false
	}
	if createUnsettled(ctx, req.Private) && state.State.ValueString() == stateDeleting {
		refuseCreateTeardown(&resp.Diagnostics)
		return nil, ctx, false
	}
	held := cmp.Or(heldUID(ctx, req.Private), state.UID.ValueString())
	h := heldCluster{r.meta.Client, target, state.ID.ValueString(), held}
	if plan.AdoptOnly.ValueBool() {
		h.confirmAdoption(ctx, req, resp, plan, state)
		return nil, ctx, false
	}
	if refuseUncheckedKeys(ctx, req.Private, &resp.Diagnostics) {
		return nil, ctx, false
	}
	record := loadCreateRecord(ctx, req.Private, held)
	u = &clusterUpdate{
		r: r, req: req, resp: resp,
		h:    h,
		plan: plan, prior: state, state: state, observed: state,
		// Preflight replaces req.State with a live observation. Capture the planned edit first.
		mixed:  !onlyResume(req.Plan.Raw, req.State.Raw),
		record: record, loaded: record, successExecution: record.executionForSuccess(ctx, req.Private),
		unconfirmed: unconfirmedClusterCreate(state, held) || createUnsettled(ctx, req.Private) && state.State.ValueString() != failedState,
	}
	// The public plan still carries the configured pin. Use the verified
	// binding for this update's version checks and write routing.
	intent, _ := clusterVersionIntentKey.get(ctx, req.Private)
	if intent.keeps(plan.ClusterType.ValueString(), state.ClusterTypeResolved.ValueString()) {
		u.plan.ClusterType = state.ClusterTypeResolved
	}
	u.token, u.retag = record.tokenTagStale(ctx, req.Config)
	if u.retag && u.plan.TagsAll.IsUnknown() {
		var d diag.Diagnostics
		u.plan.TagsAll, d = r.meta.defaultTags().merge(ctx, u.plan.Tags)
		if resp.Diagnostics.Append(d...); resp.Diagnostics.HasError() {
			return u, ctx, false
		}
	}
	if u.busySettingOnly(ctx) {
		next := planOverPrior(plan, state)
		if deferred, _ := deferredPoolMetadataKey.get(ctx, req.Private); deferred {
			next.NodePool = state.NodePool
		}
		resp.Diagnostics.Append(resp.State.Set(ctx, &next)...)
		return nil, ctx, false
	}
	p := clusterPin(ctx, req.Private, u.h, state)
	ctx = u.permit(watchPin(ctx, p), p)
	ctx = u.withResendCheck(ctx)
	return u, ctx, u.preflight(ctx) && u.admitChange(ctx, req.Private)
}

func (u *clusterUpdate) preflight(ctx context.Context) bool {
	_, metadataMayChange, _ := u.plan.metadata().patch(ctx, u.state.metadata())
	if u.state.State.ValueString() == creatingState && !u.unconfirmed && !u.retag && !u.mixed {
		return true
	}
	if metadataMayChange || !onlyProviderSettingsChanged(u.plan, u.state) || u.unconfirmed || u.retag {
		if !u.readConfirmed(ctx, true) {
			if u.unconfirmed {
				u.resp.Diagnostics.AddError("Could not finish waiting for the cluster's create", "The confirmation read failed. Plan again with the same configuration after checking ownership.")
			}
			return false
		}
		u.record.observeTag(u.observed.uid, u.remoteToken)
	}
	u.retag = u.retag && u.h.uid != "" && u.remoteToken != u.token
	u.recordObserved(ctx)
	return true
}

func (r *clusterResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	defer func() {
		rememberClusterVersionIntent(ctx, req.Plan, req.Private, resp)
	}()
	defer preservePlannedValues(ctx, req.Plan, &resp.State, &resp.Diagnostics)
	defer recordUpdatedOptIn(ctx, r.meta, req, resp)
	if onlyOptIn(req) {
		return
	}
	ctx = trackSent(ctx)
	defer sentBeforeError(ctx, &resp.Diagnostics)
	u, confirmCtx, admitted := r.admitUpdate(ctx, &req, resp)
	if u == nil {
		return
	}
	ctx = confirmCtx
	defer func() {
		if u.createSucceeded {
			resp.Diagnostics.Append(u.record.saveSuccess(ctx, resp.Private)...)
		} else if u.record != u.loaded {
			resp.Diagnostics.Append(u.record.save(ctx, resp.Private)...)
		}
	}()
	deferred, _ := deferredPoolMetadataKey.get(ctx, req.Private)
	// A saved plan can skip the refresh that marks a v0.1.0 row.
	if deferred || (u.prior.UID.ValueString() == "" && heldUID(ctx, req.Private) != "" && !explicitImport(ctx, req.Private)) {
		defer u.keepPoolMetadataOnRefusal(ctx, deferred)
	}
	if !admitted {
		return
	}
	resumed, done := u.finishPending(ctx)
	if done || !u.checkRecoveryEdit(ctx) {
		return
	}
	u.finishReceiptRotation(ctx, &u.state, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	u.observed.ownershipReceipt = u.state.ownershipReceipt

	outer := ctx
	ctx, cancel := withTimeout(ctx, u.plan.Timeouts.Update, r.meta.Wait.Timeout, &resp.Diagnostics)
	defer cancel()
	if resp.Diagnostics.HasError() {
		return
	}
	if u.write(ctx, outer, resumed) {
		u.readback(ctx)
	}
}

func (u *clusterUpdate) write(ctx, outer context.Context, resumed resumable[clusterModel]) bool {
	if !u.writeChanges(ctx) {
		return false
	}
	if !u.queued && !u.metadataChanged {
		u.sendNothing(ctx, outer, resumed)
		return false
	}
	return u.awaitWrites(ctx)
}

func (u *clusterUpdate) sendNothing(ctx, outer context.Context, resumed resumable[clusterModel]) {
	if u.plan.OnDestroyBusy.Equal(u.state.OnDestroyBusy) && resumed.finish(outer, *u.req, u.resp) {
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
}

func (u *clusterUpdate) readback(ctx context.Context) {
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
		return
	}
	if !found {
		resp.Diagnostics.AddError(
			"The cluster disappeared during the update",
			fmt.Sprintf("Reading %q after the change answered 404.", u.h.id),
		)
		return
	}
	pinCreate(ctx, resp.Private, next.uid, next.createToken, next.ownershipReceipt, &resp.Diagnostics)
	u.record.observeTag(next.uid, next.createToken)
	resp.Diagnostics.Append(resp.State.Set(ctx, &next)...)
	if !resp.Diagnostics.HasError() {
		resp.Diagnostics.Append(recordUnmanagedPoolCounts(ctx, resp.Private, next, answer.cluster)...)
	}
	if u.unconfirmed && next.State.ValueString() == settledState {
		resp.Diagnostics.Append(u.checkRecoveryEvidence(ctx, next, false)...)
	}
	if deferred, _ := deferredPoolMetadataKey.get(ctx, u.req.Private); deferred && !resp.Diagnostics.HasError() {
		resp.Diagnostics.Append(deferredPoolMetadataKey.clear(ctx, resp.Private)...)
	}
}
