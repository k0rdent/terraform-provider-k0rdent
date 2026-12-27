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
	want, more := r.claimUpdatePlan(ctx, plan)
	ds.Append(more...)
	// Keep the update's intermediate results out of the Create response.
	updateResp := &resource.UpdateResponse{State: resp.State, Private: resp.Private, Diagnostics: ds}
	u := &clusterUpdate{r: r, resp: updateResp, h: h, plan: want, state: state, observed: state,
		remoteToken: state.createToken, claimToken: claim.token, claim: claim,
		claimedCounts: answer.cluster.SettledSizes().ByID, poolMetadata: claim.poolMetadata}
	sizes, more := clusterPoolsFromModel(ctx, plan.NodePool)
	updateResp.Diagnostics.Append(more...)
	if updateResp.Diagnostics.HasError() {
		return answer, updateResp.Diagnostics
	}
	for id, size := range sizes {
		if int64(size) < u.claimedCounts[id] {
			updateResp.Diagnostics.AddError("Cannot confirm a pool decrease", "Check the node counts before taking over the cluster.")
			return answer, updateResp.Diagnostics
		}
	}
	p := &objectPin{target: h.target, id: h.id, uid: h.uid}
	ctx = u.permit(watchPin(ctx, p), p)
	ctx = u.withResendCheck(ctx)
	if u.admitChange(ctx, resp.Private) {
		answer = u.applyClaimChanges(ctx, answer)
		if !updateResp.Diagnostics.HasError() && claim.missingToken != "" {
			answer = u.writeMissingToken(ctx, answer)
		}
		if updateResp.Diagnostics.HasError() {
			warnClaimRetry(&updateResp.Diagnostics)
		}
	}
	sentBeforeError(ctx, &updateResp.Diagnostics)
	return answer, updateResp.Diagnostics
}

// writeMissingToken puts the configured token on a cluster that `adopt_uid`
// named and that has none. The takeover goes by that token from then on.
func (u *clusterUpdate) writeMissingToken(ctx context.Context, answer clusterAnswer) clusterAnswer {
	state, ds := clusterObservationStateFrom(ctx, *answer.cluster, u.plan, u.r.meta.defaultTags())
	u.resp.Diagnostics.Append(ds...)
	if ds.HasError() {
		return answer
	}
	u.state, u.token, u.retag = state, u.claim.missingToken, true
	u.writeToken(ctx)
	if u.resp.Diagnostics.HasError() {
		return answer
	}
	u.claim.token, u.claimToken, u.claim.missingToken = u.token, u.token, ""
	return u.readClaimResult(ctx, answer)
}

// claimUpdatePlan settles the tags the claim sends. A name, a description and
// tags the configuration leaves out stay so, and the patch skips them.
func (r *clusterResource) claimUpdatePlan(ctx context.Context, plan clusterModel) (clusterModel, diag.Diagnostics) {
	if plan.Tags.IsUnknown() || !plan.TagsAll.IsUnknown() {
		return plan, nil
	}
	var ds diag.Diagnostics
	plan.TagsAll, ds = r.meta.defaultTags().merge(ctx, plan.Tags)
	return plan, ds
}

func (u *clusterUpdate) applyClaimChanges(ctx context.Context, answer clusterAnswer) clusterAnswer {
	ds := &u.resp.Diagnostics
	ctx, cancel := withTimeout(ctx, u.plan.Timeouts.Update, u.r.meta.Wait.Timeout, ds)
	defer cancel()
	if ds.HasError() || !u.writeChanges(ctx) {
		return answer
	}
	if u.queued || u.metadataChanged {
		return u.readClaimResult(ctx, answer)
	}
	if confirmClusterClaim(ctx, u.h, answer, u.claimToken, ds) {
		u.checkClaimResult(ctx, *answer.cluster, ds)
	}
	return answer
}

// readClaimResult waits for what the claim sent and reads the cluster once
// more. The create saves the cluster of that read, so everything is checked on it.
func (u *clusterUpdate) readClaimResult(ctx context.Context, before clusterAnswer) clusterAnswer {
	if !u.awaitWrites(ctx) {
		return before
	}
	answer := u.h.get(ctx)
	if confirmClusterClaim(ctx, u.h, answer, u.claimToken, &u.resp.Diagnostics) {
		u.checkClaimResult(ctx, *answer.cluster, &u.resp.Diagnostics)
	}
	return answer
}

func (u *clusterUpdate) checkClaimResult(ctx context.Context, c cluster.Observation, ds *diag.Diagnostics) {
	prior := u.plan
	prior.NodePool = clusterModel{}.NodePool
	got, more := clusterObservationStateFrom(ctx, c, prior, u.r.meta.defaultTags())
	ds.Append(more...)
	_, metadataDiffers, more := u.plan.metadata().takeover(ctx, got.metadata())
	ds.Append(more...)
	want, more := clusterPoolsFromModel(ctx, u.plan.NodePool)
	ds.Append(more...)
	have, more := clusterPoolsFromModel(ctx, got.NodePool)
	ds.Append(more...)
	state := got.State.ValueString()
	change, _ := classifyRefChange(u.plan.ClusterType.ValueString(), boundRef(got), k0rdent.ClusterState(state))
	_, _, lowered := storageLowered(u.plan, got)
	settled := state == string(k0rdent.ClusterStateActive) && change == refUnchanged
	kept, missing := poolMetadataUpdates(u.poolMetadata, c)
	poolsKept := len(kept) != 0 || len(missing) != 0
	if !settled || !u.claimedSettingsMatch(got, metadataDiffers, lowered) || !configuredPoolsMatch(want, have) || poolsKept {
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
		if now.state == k0rdent.ClusterStateFailed {
			return errors.New("the cluster has not settled. No further change was sent")
		}
		return fmt.Errorf("the cluster has not settled. It's `%s`. No further change was sent. "+
			"Apply again once the cluster is `active`", now.state)
	}
	if err := u.checkWriteBase(ctx, got); err != nil {
		return err
	}
	if u.claim == nil {
		return nil
	}
	if u.claimToken != createTokenOf(presentMap(got.Tags)) {
		return errors.New("the cluster no longer reports the configured create token")
	}
	var d diag.Diagnostics
	if !(clusterClaim{r: u.r, h: u.h, plan: u.plan, observed: u.claim}).confirmInputs(ctx, got, &d) {
		return errors.New("the cluster no longer matches the requested ClusterType or SSH users")
	}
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
