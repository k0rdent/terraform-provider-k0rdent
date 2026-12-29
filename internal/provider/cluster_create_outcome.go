package provider

import (
	"cmp"
	"context"
	"errors"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

func (c clusterCreate) finish(ctx context.Context, create convergingCreate, target clusterTarget, plan tfsdk.Plan) {
	r, model, observed, resp := c.r, c.model, c.observed, c.resp
	ctx = trackSent(ctx)
	adoptOnly := model.AdoptOnly.ValueBool()
	outcome, made, ds := observed.submit(ctx, create, adoptOnly)
	resp.Diagnostics.Append(ds...)
	if outcome == createFailed {
		return
	}
	h := heldCluster{r.meta.Client, target, made.id, cmp.Or(observed.uid, made.uid)}
	if adoptOnly {
		r.requireAdoptionImport(ctx, h, observed, &resp.Diagnostics)
		return
	}
	regularClaim := observed.isClaim(adoptOnly)
	if regularClaim && h.uid != "" && !c.checkClaimInputs(ctx, h, &resp.Diagnostics) {
		return
	}
	keep := model.OnCreateTimeout.ValueString() == createTimeoutKeeps
	token := create.key.durableToken
	var reply createEvent = claimedCreateReply{uid: observed.uid}
	if observed.createdHere {
		reply = acceptedCreateReply{now: clusterNow{uid: observed.uid}}
	}
	record := advance(createEvidence(createRecord{}), reply).record
	claim := claimedCreateVerdict(adoptOnly, observed.createdHere, token, keep, observed.state)
	resp.Diagnostics.Append(claim.diagnostics...)
	if claim.diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(recordUnconfirmed(ctx, plan, &resp.State, made.id)...)
	setCreatedScope(ctx, target, &resp.State, &resp.Diagnostics)
	defer record.saveClusterCreate(ctx, observed, keep, resp)
	if resp.Diagnostics.HasError() || outcome == createUnconfirmed {
		return
	}
	h.uid = observed.uid
	pinCreate(ctx, resp.Private, h.uid, observed.token, observed.expectedReceipt(), &resp.Diagnostics)
	if observed.createdHere {
		recordClusterOwnership(ctx, &resp.State, resp.Private, observed.receipt, &resp.Diagnostics)
	}
	budget := ctx
	ctx, release := keptFillReserve(ctx, keep)
	defer release()
	err := r.waitForCreatedCluster(ctx, observed.waitStart(budget, keep), h, observed)

	recovery := clusterCreateRecovery{keep: keep, adoptOnly: adoptOnly, waitErr: err}
	v := c.verdict(ctx, h, &record, recovery)
	c.recordStop(ctx, err, v, keep)
	v = c.finishCreateTransfer(ctx, h, v, adoptOnly)

	if v.clear {
		resp.State.Raw = tftypes.NewValue(resp.State.Raw.Type(), nil)
		resp.Diagnostics.Append(unsettledCreateKey.clear(ctx, resp.Private)...)
	}
	if v.state != "" {
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root(nameState), types.StringValue(v.state))...)
	}
	c.recordKeptCluster(budget, target, recovery, v, &record)
	record.CompletedAt = v.failedAt
	if !resp.State.Raw.IsNull() {
		v.diagnostics = taintedWithoutToken(v.diagnostics, nameCluster, ResourceName(clusterResourceSuffix))
		if v.failedRead {
			v.diagnostics = taintedAfterFailedRead(v.diagnostics, nameCluster, ResourceName(clusterResourceSuffix))
		}
	}
	resp.Diagnostics.Append(v.diagnostics...)
}

func (c clusterCreate) finishCreateTransfer(ctx context.Context, h heldCluster, v createVerdict, adoptOnly bool) createVerdict {
	observed := c.observed
	if observed.isClaim(adoptOnly) && !v.clear {
		h.uid = observed.uid
		rotation := clusterReceiptRotation{Receipt: observed.receipt, TagDigest: tokenDigest(observed.token)}
		v = c.transferClaimedReceipt(ctx, h, rotation, v)
	}
	if observed.isClaim(false) {
		c.r.finishTransfer(ctx, h, observed, &v, c.resp)
	}
	return v
}

func (o *clusterCreateObservation) isClaim(adoptOnly bool) bool {
	return o.durableToken && !adoptOnly && !o.createdHere
}

func (c clusterCreate) verdict(ctx context.Context, h heldCluster, record *createRecord, recovery clusterCreateRecovery) createVerdict {
	observed, resp := c.observed, c.resp
	if err := recovery.waitErr; err != nil {
		var identity *clusterIdentityError
		missing := errors.As(err, &identity) && identity.returnedNoUID() && observed.createdWithUID()
		if !missing && observed.requiresProofAfterWaitError() && (observed.uid == "" || identity != nil) {
			v := createVerdict{clear: true}
			addAdvisedError(&v.diagnostics, "Could not confirm the cluster's identity", "No cluster was recorded. Check the requested ID, UID and create token before retrying.", err)
			return v
		}
		return stoppedClusterCreateVerdict(observed, err, recovery.keep, observed.durableToken)
	}
	h.uid = observed.uid
	record.UID = observed.uid
	intent := createReadbackIntent{state: observed.state, keep: recovery.keep, adopt: recovery.adoptOnly, created: observed.createdHere,
		durableToken: observed.durableToken}
	m, v := c.readCreated(ctx, h, createEvidence(*record), intent)
	if keptReadback(ctx, v, observed.uid) {
		return createVerdict{unresolved: true, diagnostics: diag.Diagnostics{keptReadbackWarning(nameCluster, clusterRefreshOutcome)}}
	}
	observed.uid = cmp.Or(observed.uid, m.uid)
	if !v.project && !v.clear && m.uid != "" {
		observed.projected = &m // What the readback read, for a kept create to record.
	}
	if v.project {
		resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
		recordClusterOwnership(ctx, &resp.State, resp.Private, m.ownershipReceipt, &resp.Diagnostics)
		record.UID = observed.uid
		record.observeTag(m.uid, m.createToken)
	}
	return v
}

// keptReadback reports a readback the run interrupted after the wait saw
// the cluster `active`, with its UID verified, and that received no failure,
// teardown or other identity (createVerdict.readCut). Its errors come only
// from the interrupt, so the cluster is kept untainted and unresolved, as a
// stopped wait keeps it.
func keptReadback(ctx context.Context, v createVerdict, uid string) bool {
	if !interruptedRun(ctx) || uid == "" || !v.readCut || !v.diagnostics.HasError() {
		return false
	}
	return !v.clear && !v.project && v.state != failedState && !goingAway(v.state)
}

func (c clusterCreate) checkClaimInputs(ctx context.Context, h heldCluster, diags *diag.Diagnostics) bool {
	observed := c.observed
	answer := h.get(ctx)
	if !confirmClusterClaim(ctx, h, answer, observed.token, diags) {
		return false
	}
	if !observed.sentCreate && observed.adoptedReceipt != ownershipReceipt(&answer.cluster.Tags) {
		diags.AddError("The create receipt changed", "No new state row was recorded. Check ownership before retrying.")
		return false
	}
	observed.adoptedReceipt = ownershipReceipt(&answer.cluster.Tags)
	if observed.sentCreate && observed.adoptedReceipt == observed.receipt {
		observed.createdHere = true
		return true
	}
	return c.claim(h).confirmInputs(ctx, *answer.cluster, diags)
}

func (c clusterCreate) recordStop(ctx context.Context, err error, v createVerdict, keep bool) {
	resp := c.resp
	switch {
	case err != nil:
		recordStoppedCreate(ctx, err, &resp.State, resp.Private, &resp.Diagnostics)
	case v.unresolved || c.failedButKept(v, keep):
		recordStoppedCreate(ctx, errors.New("the create readback was inconclusive"), &resp.State, resp.Private, &resp.Diagnostics)
	default:
		resp.Diagnostics.Append(unsettledCreateKey.clear(ctx, resp.Private)...)
	}
}

// failedButKept reports a create whose verdict failed while the cluster it
// observed, with a UID, is kept and isn't being deleted. A readback that
// received another object isn't kept: its identity error settles the run.
func (c clusterCreate) failedButKept(v createVerdict, keep bool) bool {
	if v.rejected {
		return false
	}
	return v.diagnostics.HasError() && keep && c.observed.uid != "" && !goingAway(v.state)
}

func (c clusterCreate) transferClaimedReceipt(ctx context.Context, h heldCluster, rotation clusterReceiptRotation, v createVerdict) createVerdict {
	observed, resp := c.observed, c.resp
	if v.project {
		return v
	}
	if v.diagnostics.HasError() {
		return createVerdict{clear: true, diagnostics: diag.Diagnostics{diag.NewErrorDiagnostic("Could not finish the cluster claim",
			"No new state row was recorded. The cluster did not settle under this claim. Check its state and ownership. Retry the same create after the cluster settles.")}}
	}
	if v.state == failedState {
		verify := func(ctx context.Context, got cluster.Observation) bool {
			return stateString(got.State) == failedState && c.claim(h).confirmInputs(ctx, got, &v.diagnostics)
		}
		ctx = context.WithValue(ctx, transferKey{}, &observed.transferSent)
		ctx = withHandoff(ctx, c.r.meta, derivedIDScope{h.target, clusterResourceSuffix}, h.id)
		h.rotateClusterReceipt(ctx, observed.adoptedReceipt, rotation, verify, &v.diagnostics)
		if !v.diagnostics.HasError() {
			recordClusterOwnership(ctx, &resp.State, resp.Private, rotation.Receipt, &v.diagnostics)
			return v
		}
	}
	v.clear, v.state = true, ""
	v.diagnostics = v.diagnostics.Errors()
	if !v.diagnostics.HasError() {
		v.diagnostics.AddError("Could not protect the claimed cluster before returning",
			"The create receipt couldn't be transferred while the cluster was unsettled. No new state row was recorded, "+
				"and the original state copy is unchanged. Retry the same create after the cluster settles.")
	}
	return v
}

func stoppedClusterCreateVerdict(observed *clusterCreateObservation, err error, keep, token bool) createVerdict {
	created := observed.createdHere || !token
	prior := createRecord{UID: observed.uid, Execution: observed.firstExecution}
	event := stoppedCreateWait{err: err, latest: observed.latest, sawActive: observed.sawActive}
	advanced := advance(createEvidence(prior), event)
	return initialCreateVerdict(event, advanced, keep, token, created, observed.state)
}

func (r *createRecord) saveClusterCreate(ctx context.Context, observed *clusterCreateObservation, keep bool, resp *resource.CreateResponse) {
	if observed.uid == "" || resp.State.Raw.IsNull() {
		return
	}
	r.UID, r.TokenSent = observed.uid, observed.durableToken
	if !r.CompletedAt.IsZero() || keep && observed.createdHere && !observed.createSucceeded {
		r.Execution = observed.firstExecution
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("uid"), types.StringValue(observed.uid))...)
	resp.Diagnostics.Append(recordUID(ctx, resp.Private, observed.uid)...)
	resp.Diagnostics.Append(r.save(ctx, resp.Private)...)
}
