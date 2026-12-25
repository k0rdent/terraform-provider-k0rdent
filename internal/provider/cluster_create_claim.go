package provider

import (
	"context"
	"errors"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

func (cc clusterClaim) reconcile(ctx context.Context, answer clusterAnswer, resp *resource.CreateResponse) (clusterAnswer, diag.Diagnostics) {
	r, h, plan, claim := cc.r, cc.h, cc.plan, cc.observed
	prior := plan
	prior.NodePool = clusterModel{}.NodePool // Compare against every pool the platform actually reported.
	state, ds := clusterObservationStateFrom(ctx, *answer.cluster, prior, r.meta.defaultTags())
	if ds.HasError() {
		return answer, ds
	}
	want, more := r.claimUpdatePlan(ctx, plan, state)
	ds.Append(more...)
	// Keep the update's intermediate results out of the Create response.
	updateResp := &resource.UpdateResponse{State: resp.State, Private: resp.Private, Diagnostics: ds}
	u := &clusterUpdate{r: r, resp: updateResp, h: h, plan: want, state: state, observed: state,
		remoteToken: state.createToken, claimToken: claim.token, claimReceipt: claim.receipt, claim: claim,
		poolMetadata: claim.poolMetadata}
	p := &objectPin{target: h.target, id: h.id, uid: h.uid, proof: proofFor(claim.token, claim.adoptedReceipt)}
	ctx = u.permit(watchPin(ctx, p), p)
	ctx = u.withResendCheck(ctx)
	if u.admitChange(ctx, resp.Private) {
		answer = u.applyClaimChanges(ctx, answer)
		if updateResp.Diagnostics.HasError() {
			warnClaimRetry(&updateResp.Diagnostics)
		}
	}
	sentBeforeError(ctx, &updateResp.Diagnostics)
	return answer, updateResp.Diagnostics
}

func (r *clusterResource) claimUpdatePlan(ctx context.Context, plan, state clusterModel) (clusterModel, diag.Diagnostics) {
	if plan.DisplayName.IsUnknown() {
		plan.DisplayName = state.DisplayName
	}
	if plan.Description.IsUnknown() {
		plan.Description = state.Description
	}
	if plan.Tags.IsUnknown() {
		plan.Tags, plan.TagsAll = state.Tags, state.TagsAll
	} else if plan.TagsAll.IsUnknown() {
		var ds diag.Diagnostics
		plan.TagsAll, ds = r.meta.defaultTags().merge(ctx, plan.Tags)
		return plan, ds
	}
	return plan, nil
}

func (u *clusterUpdate) applyClaimChanges(ctx context.Context, answer clusterAnswer) clusterAnswer {
	ds := &u.resp.Diagnostics
	ctx = withHandoff(ctx, u.r.meta, derivedIDScope{u.h.target, clusterResourceSuffix}, u.h.id)
	ctx, cancel := withTimeout(ctx, u.plan.Timeouts.Update, u.r.meta.Wait.Timeout, ds)
	defer cancel()
	if ds.HasError() || !u.writeChanges(ctx) {
		return answer
	}
	if u.queued || u.metadataChanged {
		if !u.awaitWrites(ctx) {
			return answer
		}
		answer = u.h.get(ctx)
	}
	if confirmClusterClaim(ctx, u.h, answer, u.claimToken, ds) {
		u.checkClaimResult(ctx, *answer.cluster, ds)
	}
	return answer
}

func (u *clusterUpdate) checkClaimResult(ctx context.Context, c cluster.Observation, ds *diag.Diagnostics) {
	prior := u.plan
	prior.NodePool = clusterModel{}.NodePool
	got, more := clusterObservationStateFrom(ctx, c, prior, u.r.meta.defaultTags())
	ds.Append(more...)
	if u.claimReceipt != "" && got.ownershipReceipt != u.claimReceipt {
		ds.AddError("Could not confirm the adopted cluster's receipt", "The platform did not report the new receipt after updating the cluster.")
	}
	_, metadataDiffers, more := u.plan.metadata().patch(ctx, got.metadata())
	ds.Append(more...)
	unequalPools := clusterClaim{r: u.r, h: u.h, plan: u.plan, observed: u.claim}.unequalPools(ctx, c, ds)
	state := got.State.ValueString()
	change, _ := classifyRefChange(u.plan.ClusterType.ValueString(), boundRef(got), k0rdent.ClusterState(state))
	_, _, lowered := storageLowered(u.plan, got)
	settled := state == string(k0rdent.ClusterStateActive) && change == refUnchanged
	kept, missing := poolMetadataUpdates(u.poolMetadata, c)
	poolsKept := len(kept) != 0 || len(missing) != 0
	if !settled || !u.claimedSettingsMatch(got, metadataDiffers, lowered) || unequalPools != "" || poolsKept {
		ds.AddError("The claimed cluster did not reach the planned settings",
			fmt.Sprintf("The platform still reports different settings for %q after the update.", u.h.id))
	}
}

// claimedSettingsMatch reports whether the claimed cluster's metadata,
// security groups and storage match the plan. It runs only once the state
// and version have settled.
func (u *clusterUpdate) claimedSettingsMatch(got clusterModel, metadataDiffers, lowered bool) bool {
	return !metadataDiffers && !securityGroupsChanged(u.plan, got) && !storageRaised(u.plan, got) && !lowered
}

func configuredPoolsMatch(want, have map[string]int) bool {
	for pool, count := range want {
		if actual, ok := have[pool]; !ok || actual != count {
			return false
		}
	}
	return true
}

// Imports can list extra pools and a pinned version of the configured
// ClusterType. Neither difference sends a write by itself.
func (u *clusterUpdate) busySettingOnly(ctx context.Context) bool {
	if u.retag || u.plan.OnDestroyBusy.Equal(u.state.OnDestroyBusy) {
		return false
	}
	if _, rotation := clusterReceiptRotationKey.get(ctx, u.resp.Private); rotation {
		return false
	}
	if onlyResumeExcept(u.req.Plan.Raw, u.req.State.Raw, onDestroyBusyAttribute) {
		return true
	}
	if u.state.State.ValueString() != creatingState || !poolMetadataRecorded(ctx, u.req.Config, u.req.State) {
		return false
	}
	plan := planOverPrior(u.plan, u.state)
	if _, changed, d := plan.metadata().patch(ctx, u.state.metadata()); changed || d.HasError() {
		return false
	}
	if _, _, lowered := storageLowered(plan, u.state); lowered {
		return false
	}
	want, d := clusterPoolsFromModel(ctx, plan.NodePool)
	have, more := clusterPoolsFromModel(ctx, u.state.NodePool)
	if d.HasError() || more.HasError() || !configuredPoolsMatch(want, have) {
		return false
	}
	plan.NodePool = u.state.NodePool
	return onlyProviderSettingsChanged(plan, u.state)
}

// The write permit reads the cluster again before each send, including retries.
func (u *clusterUpdate) permit(ctx context.Context, p *objectPin) context.Context {
	return withPermit(ctx, func(ctx context.Context) error {
		read := u.h.reader("before update")
		check := func(got cluster.Observation) error {
			return u.allowUpdateWrite(ctx, got)
		}
		err := verifyLive(ctx, p, read, check)
		var omitted omittedSavedPool
		if errors.As(err, &omitted) {
			return verifyLive(ctx, p, read, check)
		}
		return err
	})
}

func (u *clusterUpdate) allowUpdateWrite(ctx context.Context, got cluster.Observation) error {
	now := snapshotOfCluster(got)
	// A synchronous metadata PATCH can run alongside a resize.
	// The identity and ownership checks still apply.
	concurrent := u.metadataOnly && string(now.state) == updatingState
	repairs, err := u.allowGroupsWrite(ctx, got, now)
	if err != nil {
		return err
	}
	if !concurrent && !repairs && string(now.state) != settledState && !u.keptFailure(now) {
		return errors.New("the cluster has not settled. No further change was sent")
	}
	if err := u.checkWriteBase(ctx, got); err != nil {
		return err
	}
	if u.claim == nil {
		return nil
	}
	var d diag.Diagnostics
	if !(clusterClaim{r: u.r, h: u.h, plan: u.plan, observed: u.claim}).confirmInputs(ctx, got, &d) {
		return errors.New("the cluster no longer matches the requested access, storage, type or node pools")
	}
	u.claim.transferSent = true
	return nil
}

func (u *clusterUpdate) keptFailure(now clusterNow) bool {
	if u.claim != nil || string(now.state) != failedState || u.state.State.ValueString() != failedState || !onlyProviderSettingsChanged(u.plan, u.state) {
		return false
	}
	if u.record.failed() {
		return u.record.matches(now)
	}
	return !waitsOnFailed(u.plan.OnFailed, u.state.failed) && now == u.confirmation
}
