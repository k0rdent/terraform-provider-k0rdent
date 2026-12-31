package provider

import (
	"context"
	"errors"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

type clusterUpdate struct {
	r                        *clusterResource
	req                      *resource.UpdateRequest
	resp                     *resource.UpdateResponse
	h                        heldCluster
	plan                     clusterModel
	prior, state, observed   clusterModel
	record, loaded           createRecord
	confirmation             clusterNow
	confirmedPoolCounts      map[string]int64
	savedPoolIDs             []string
	addedPools, removedPools []savedPoolCount
	unmanagedPoolCountsKnown bool
	upgradePools             *upgradePoolBase
	sawBinding               bool
	// built is set for a cluster marked as once active, sawActive when this
	// update saw it active.
	built, sawActive   bool
	createSucceeded    bool
	successExecution   string
	unconfirmed, retag bool
	mixed              bool // The original plan includes an edit in addition to the wait.
	token, remoteToken string
	claimToken         string

	metadataChanged, queued, leftFailed bool
	scaledUp                            []k0rdent.ClusterNodePoolScaleRequest // The growth this update sent outside an upgrade.
	metadataOnly                        bool
	resendGroups                        bool // retry the failed group change
	groupsExecution                     string
	running                             runningOperation // What the cluster ran when the plan read it.
	landed                              string           // The version that operation took it to, once a read shows it.
	landedPools                         map[string]int64 // The counts it left pools at, on the way to the planned ones.
	claim                               *clusterCreateObservation
	claimedCounts                       map[string]int64 // The pool counts a takeover read before its first write.

	// poolMetadata is the labels and taints this update planned to write,
	// poolMetadataBase the sets the plan saw, and live the cluster the last
	// confirmation read.
	poolMetadata, poolMetadataBase map[string]poolMetadata
	live                           cluster.Observation
	// introducedPoolSets is the sets admission dropped for pools the upgrade
	// adds, which the first version listing each pool on the route it read
	// already gives it. The upgrade checks them again against the route each
	// step takes.
	introducedPoolSets map[string]poolMetadata
}

type clusterMetadataPatchKey struct{}
type clusterPoolMetadataPatchKey struct{}
type clusterTokenPatchKey struct{}

// ownershipSettled reports an update that neither confirms nor claims the
// cluster. A new create token doesn't count, because it goes out after every
// other change.
func (u *clusterUpdate) ownershipSettled() bool {
	return !u.unconfirmed && u.claim == nil
}

// recoveryWrites reports whether resuming the create also sends an edit or a retag.
func (u *clusterUpdate) recoveryWrites() bool {
	return u.mixed || u.retag
}

func (u *clusterUpdate) resumesCreate() bool {
	return u.unconfirmed || u.state.State.ValueString() == creatingState || u.record.pending() && u.state.State.ValueString() == failedState
}

// wasBuilt reports whether the row's cluster was ever seen active.
func (u *clusterUpdate) wasBuilt() bool {
	return u.built || u.sawActive || u.prior.State.ValueString() == settledState
}

// saveRecord saves what this update learned about the cluster's create. A row
// saved in another state than `active` no longer shows that the cluster was
// built, so private data does.
func (u *clusterUpdate) saveRecord(ctx context.Context) {
	var saved types.String
	diags := &u.resp.Diagnostics
	if !u.resp.State.Raw.IsNull() {
		diags.Append(u.resp.State.GetAttribute(ctx, path.Root(nameState), &saved)...)
	}
	if u.h.uid != "" && !u.built && u.wasBuilt() && saved.ValueString() != settledState {
		diags.Append(builtClusterKey.set(ctx, u.resp.Private, u.h.uid)...)
	}
	if u.createSucceeded {
		diags.Append(u.record.saveSuccess(ctx, u.resp.Private)...)
	} else if u.record != u.loaded {
		diags.Append(u.record.save(ctx, u.resp.Private)...)
	}
}

// settleRetag skips a redundant write when the cluster already has the
// configured token. It records the digest immediately so a later refusal won't
// lose that information.
func (u *clusterUpdate) settleRetag(live string) {
	if !u.retag || live != u.token {
		return
	}
	u.retag = false
	u.recordToken()
}

// recordToken remembers which token the cluster holds, so the next plan
// doesn't write it again.
func (u *clusterUpdate) recordToken() {
	u.record.observeOwnToken(u.h.uid, u.token)
}

func (u *clusterUpdate) confirm(ctx context.Context) bool {
	if !u.readConfirmed(ctx, false) {
		return false
	}
	u.recordObserved(ctx)
	return true
}

func (u *clusterUpdate) recordObserved(ctx context.Context) {
	u.state = clusterUpdateSettings(u.plan, u.observed)
	if u.req != nil {
		u.resp.Diagnostics.Append(u.req.State.Set(ctx, &u.state)...)
	}
	u.resp.Diagnostics.Append(u.resp.State.Set(ctx, clusterUpdateResult(u.plan, u.state))...)
}

func (u *clusterUpdate) keepPoolMetadataOnRefusal(ctx context.Context, deferred bool) {
	resp := u.resp
	wrote := wroteSomething(ctx)
	if !resp.Diagnostics.HasError() || wrote || resp.State.Raw.IsNull() {
		return
	}
	var state clusterModel
	diags := resp.State.Get(ctx, &state)
	resp.Diagnostics.Append(diags...)
	if diags.HasError() {
		return
	}
	// Admission uses the live observation. Restore deferred fields in the response.
	if !deferred && state.UID.ValueString() != heldUID(ctx, u.req.Private) {
		return
	}
	pending := retainLegacyPoolMetadata(ctx, u.prior, state, &resp.State, &resp.Diagnostics)
	if pending && !deferred {
		resp.Diagnostics.Append(deferredPoolMetadataKey.set(ctx, resp.Private, true)...)
	} else if deferred && !pending {
		resp.Diagnostics.Append(deferredPoolMetadataKey.clear(ctx, resp.Private)...)
	}
}

func (u *clusterUpdate) withResendCheck(ctx context.Context) context.Context {
	read := u.h.nowReader(func(ctx context.Context, a clusterAnswer) (clusterNow, error) {
		if a.kind == clusterAnother || a.kind == clusterNoUID {
			return clusterNow{}, a.identityError(ctx, "read before a resend")
		}
		if u.claim != nil && a.kind == clusterSame && !a.matchesClaim(u.h, u.claimToken) {
			return clusterNow{}, errors.New("the cluster no longer matches the claimed ID and create token")
		}
		return a.snapshot(), nil
	})
	return u.h.withResendConfirm(ctx, read, "the cluster is gone")
}

func (u *clusterUpdate) readConfirmed(ctx context.Context, initial bool) bool {
	return u.acceptConfirmation(ctx, u.h.get(ctx), initial)
}

func (u *clusterUpdate) acceptConfirmation(ctx context.Context, answer clusterAnswer, initial bool) bool {
	resp := u.resp
	if u.claim != nil && !confirmClusterClaim(ctx, u.h, answer, u.claimToken, &resp.Diagnostics) {
		return false
	}
	// A later VPC lookup can fail even when the cluster already confirmed success.
	u.observeRecoveryAnswer(answer)
	if initial && answer.kind == clusterSame {
		// An earlier run can have written the token without recording it.
		u.settleRetag(createTokenOf(&answer.cluster.Tags))
		if err := u.versionBase().check(ctx, *answer.cluster); err != nil {
			addStaleClusterBinding(&resp.Diagnostics, err)
			return false
		}
	}
	projection := clusterAnswerProjection{phase: "update confirmation", action: "confirm the cluster state"}
	if initial {
		projection = clusterAnswerProjection{phase: "update preflight", action: "read the cluster before updating it"}
	}
	got, found, ds := u.r.projectAnswer(ctx, answer, u.state, projection, u.resp.Private)
	if resp.Diagnostics.Append(ds...); resp.Diagnostics.HasError() {
		if initial {
			resp.Diagnostics.Append(resp.State.Set(ctx, clusterUpdateResult(u.plan, u.state))...)
		}
		return false
	}
	if !found {
		addClusterIdentityError(ctx, &resp.Diagnostics)
		return false
	}
	u.confirmation, u.live = answer.snapshot(), *answer.cluster
	u.observed, u.remoteToken = got, got.createToken
	return true
}

type clusterVersionBaseKey struct{}
type clusterUpgradeRequestKey struct{}

var errClusterUpgradeSatisfied = errors.New("the cluster already has the planned binding")

type clusterVersionBase struct {
	prior, target, reached string
	// landed accepts a version reached by the operation running at plan time
	// if the version is on the upgrade path to target.
	landed func(ctx context.Context, base clusterVersionBase, live cluster.Observation) bool
}

func (u *clusterUpdate) versionBase() clusterVersionBase {
	if u.unconfirmed {
		return clusterVersionBase{}
	}
	base := clusterVersionBase{prior: u.prior.ClusterTypeResolved.ValueString(), landed: u.landedOnTheWay}
	target := u.plan.ClusterType.ValueString()
	if sameClusterType(target, base.prior) && clusterTypeRefEquivalent(target, base.prior) == refMismatch {
		base.target = target
	}
	return base
}

// landedOnTheWay reports whether the operation running at plan time reached an
// intermediate version between the observed and configured versions. That
// version becomes the baseline for the rest of the update.
func (u *clusterUpdate) landedOnTheWay(ctx context.Context, base clusterVersionBase, live cluster.Observation) bool {
	binding := deref(live.ClusterType)
	if u.landed != "" {
		return clusterTypeRefEquivalent(u.landed, binding) != refMismatch
	}
	if base.target == "" || !u.running.isLastOf(live) || !u.r.versionBetween(ctx, u.h.target.region, base.prior, binding, base.target) {
		return false
	}
	u.landed = binding
	return true
}

func (b clusterVersionBase) atTarget(live string) bool {
	return b.target != "" && clusterTypeRefEquivalent(b.target, live) != refMismatch
}

func (b clusterVersionBase) check(ctx context.Context, got cluster.Observation) error {
	expected, live := b.prior, deref(got.ClusterType)
	// Between steps, the base follows the binding confirmed by this apply's upgrade wait.
	if b.reached != "" {
		expected = b.reached
	}
	if expected == "" || live == "" || clusterTypeRefEquivalent(expected, live) != refMismatch || b.atTarget(live) {
		return nil
	}
	if b.reached == "" && b.landed != nil && b.landed(ctx, b, got) {
		return nil
	}
	return staleClusterBinding{expected: expected, live: live}
}

// Binding history survives an omitted response. Pool membership must
// come only from the latest read of the same cluster.
func (u *clusterUpdate) observeRecoveryAnswer(a clusterAnswer) {
	if a.kind != clusterSame {
		return
	}
	u.createSucceeded = u.createSucceeded || a.snapshot().confirmsCreate(u.record.UID, u.successExecution)
	u.sawBinding = u.sawBinding || deref(a.cluster.ClusterType) != ""
	// While the create is pending, only its wait can tell that it got the
	// cluster to `active`.
	u.sawActive = u.sawActive || !u.record.pending() && a.snapshot().state == k0rdent.ClusterStateActive
	u.confirmedPoolCounts = a.cluster.SettledSizes().ByID
}

func (u *clusterUpdate) admitUpgradePoolBase(ctx context.Context, want, prior map[string]int64) error {
	base := &upgradePoolBase{counts: make(map[string]int64), ids: u.savedPoolIDs, initialRef: boundRef(u.state), want: want, running: u.running}
	live := u.live
	if checkSavedPoolPresence(base.ids, u.confirmedPoolCounts) != nil {
		if answer := u.h.get(ctx); answer.kind == clusterSame {
			u.observeRecoveryAnswer(answer)
			live = *answer.cluster
		}
	}
	for _, id := range base.ids {
		base.counts[id] = prior[id]
		current, present := u.confirmedPoolCounts[id]
		if target, planned := want[id]; present && planned && current == target {
			// The saved plan can be replayed after a scale already settled.
			base.counts[id] = current
		}
	}
	base.follow(live)
	u.upgradePools = base
	return base.check(u.confirmedPoolCounts, scaleCheck{})
}

func securityGroupsChanged(plan, state clusterModel) bool {
	if plan.SecurityGroups.IsNull() || plan.SecurityGroups.IsUnknown() {
		return false
	}
	return !plan.SecurityGroups.Equal(state.SecurityGroups)
}

// forgetUnconfigured drops the planned values of the settings the
// configuration leaves out. The plan carries them over from prior state, so
// against a live read they would look like edits.
func (u *clusterUpdate) forgetUnconfigured(ctx context.Context) {
	config := u.req.Config
	if config.Raw.Type() == nil || config.Raw.IsNull() {
		return
	}
	var groups types.List
	var ceiling types.Int64
	u.resp.Diagnostics.Append(config.GetAttribute(ctx, path.Root(nameSecurityGroups), &groups)...)
	u.resp.Diagnostics.Append(config.GetAttribute(ctx, path.Root(nameStorageCeiling), &ceiling)...)
	if groups.IsNull() {
		u.plan.SecurityGroups = types.ListUnknown(types.StringType)
	}
	if ceiling.IsNull() {
		u.plan.StorageCeilingGiB = types.Int64Unknown()
	}
}

func onlyProviderSettingsChanged(plan, state clusterModel) bool {
	change, _ := classifyRefChange(plan.ClusterType.ValueString(), boundRef(state),
		k0rdent.ClusterState(state.State.ValueString()))
	return change == refUnchanged && plan.NodePool.Equal(state.NodePool) &&
		!securityGroupsChanged(plan, state) && !storageRaised(plan, state)
}

// Only a wait that follows a write this update sent keeps polling through a brief unexplained 403.
func (u *clusterUpdate) afterWrites(read stateRead[cluster.Observation]) stateRead[cluster.Observation] {
	if !u.queued && !u.metadataChanged {
		return read
	}
	return afterAcceptedWrite(u.r.meta.Wait, read)
}

func (u *clusterUpdate) updateReader(phase string) stateRead[cluster.Observation] {
	if u.claim == nil {
		return u.h.reader(phase)
	}
	watch := clusterCreateObservation{uid: u.h.uid, token: u.claimToken, durableToken: true}
	return watch.read(u.h)
}

type savedPoolCount struct {
	id                string
	count             int64
	known             bool
	unmanagedBaseline int64
}

// updateContext starts the single budget for preflight, admission, and writes.
func (u *clusterUpdate) updateContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return withTimeout(ctx, u.plan.Timeouts.Update, u.r.meta.Wait.clusterUpdate(), &u.resp.Diagnostics)
}
