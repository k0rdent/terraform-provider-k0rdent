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
)

func (c clusterCreate) finish(ctx context.Context, create convergingCreate, target clusterTarget, plan tfsdk.Plan, reset func()) {
	r, model, observed, resp := c.r, c.model, c.observed, c.resp
	ctx = trackSent(ctx)
	recording := createRecording{taken: r.meta.takeovers, private: resp.Private}
	outcome, made, ds := observed.submit(ctx, create, recording, reset)
	resp.Diagnostics.Append(ds...)
	if outcome == createFailed {
		return
	}
	h := heldCluster{r.meta.Client, target, made.id, cmp.Or(observed.uid, made.uid)}
	keep := model.OnCreateTimeout.ValueString() == createTimeoutKeeps
	takeover, ok := c.prepareClusterClaim(ctx, made, h, keep)
	if !ok {
		return
	}
	var reply createEvent = claimedCreateReply{uid: observed.uid}
	if observed.createdHere {
		reply = acceptedCreateReply{now: clusterNow{uid: observed.uid}}
	}
	record := advance(createEvidence(createRecord{}), reply).record
	resp.Diagnostics.Append(recordUnconfirmed(ctx, plan, &resp.State, made.id)...)
	setCreatedScope(ctx, target, &resp.State, &resp.Diagnostics)
	defer record.saveClusterCreate(ctx, observed, keep, resp)
	if resp.Diagnostics.HasError() {
		return
	}
	h.uid = observed.uid
	resp.Diagnostics.Append(recordUID(ctx, resp.Private, h.uid)...)
	budget := ctx
	ctx, release := keptFillReserve(ctx, keep)
	defer release()
	err := r.waitForCreatedCluster(ctx, observed.waitStart(budget, keep), h, observed)
	if h.uid == "" && !c.allowClusterUID(ctx, made, h, takeover) {
		return
	}

	if takeover && c.needsWholeWindow(err) {
		c.warnWholeWindow(h.id)
		var done context.CancelFunc
		ctx, done = outliveOperation(ctx, wholeWindowLimit(r.meta.Wait.ProvisionalFailureWindow))
		defer done()
		budget = ctx
		start := observed.waitStart(budget, false)
		start.wholeWindow = true
		err = r.waitForCreatedCluster(ctx, start, h, observed)
	}

	recovery := clusterCreateRecovery{keep: keep && !takeover, waitErr: err}
	v := c.verdict(ctx, h, &record, recovery)
	c.recordStop(ctx, err, v, recovery.keep)
	if takeover {
		switch {
		case observed.activeAfterFailure:
			v = createVerdict{clear: true}
			addAdvisedError(&v.diagnostics, "Could not confirm that the cluster was built",
				"No state was recorded and nothing was changed or deleted. Check on the platform that the cluster finished creating before applying again. "+
					"To remove it, set `adopt_only = true`, run `terraform apply`, then run `terraform destroy`.", err)
		case v.state == failedState && !v.clear:
			v = c.finishFailedTakeover(ctx, h, v, err)
		default:
			v = finishTakeover(ctx, v, err)
		}
		recovery.keep = !v.clear
	}

	c.applyCreateVerdict(ctx, budget, target, recovery, v, &record)
}

// prepareClusterClaim confirms ownership before the create is recorded in state.
func (c clusterCreate) prepareClusterClaim(ctx context.Context, made createdAs, h heldCluster, keep bool) (takeover, ok bool) {
	takeover = c.observed.isClaim()
	kept := takeover && made.keptAtStop(ctx, keep, c.matchesAtStop(h))
	if !c.allowClusterUID(ctx, made, h, takeover) {
		return false, false
	}
	if kept {
		c.observed.createdHere = true
		return false, true
	}
	return takeover, !takeover || h.uid == "" || c.checkClaimInputs(ctx, h)
}

func (c clusterCreate) allowClusterUID(ctx context.Context, made createdAs, h heldCluster, takeover bool) bool {
	h.uid = cmp.Or(c.observed.uid, h.uid)
	reserved := made.reserved && made.uid == h.uid
	if made.rejectsUID(nameCluster, h.uid, &c.resp.Diagnostics) || takeover && h.uid != "" && !reserved && !c.take(ctx, h) {
		c.resp.State.Raw = tftypes.NewValue(c.resp.State.Raw.Type(), nil)
		return false
	}
	return true
}

func (c clusterCreate) applyCreateVerdict(ctx, budget context.Context, target clusterTarget, recovery clusterCreateRecovery, v createVerdict, record *createRecord) {
	resp := c.resp
	if v.clear {
		resp.State.Raw = tftypes.NewValue(resp.State.Raw.Type(), nil)
		resp.Diagnostics.Append(unsettledCreateKey.clear(ctx, resp.Private)...)
	}
	if v.state != "" {
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root(nameState), types.StringValue(v.state))...)
	}
	c.recordKeptCluster(budget, target, recovery, v, record)
	record.CompletedAt, record.Cancelled = v.failedAt, v.cancelled
	if !resp.State.Raw.IsNull() {
		v.diagnostics = taintedWithoutToken(v.diagnostics, nameCluster, ResourceName(clusterResourceSuffix))
		if v.failedRead {
			v.diagnostics = taintedAfterFailedRead(v.diagnostics, nameCluster, ResourceName(clusterResourceSuffix))
		}
	}
	resp.Diagnostics.Append(v.diagnostics...)
}

func (c clusterCreate) take(ctx context.Context, h heldCluster) bool {
	if c.r.meta.takeovers.takeForCreate(ctx, h.uid, c.resp.Private, &c.resp.Diagnostics) {
		return true
	}
	addDeletedElsewhere(nameCluster, h.id, &c.resp.Diagnostics)
	return false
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
	intent := createReadbackIntent{state: observed.state, keep: recovery.keep, created: observed.createdHere,
		durableToken: observed.durableToken, sawActive: observed.sawActive}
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

func (c clusterCreate) checkClaimInputs(ctx context.Context, h heldCluster) bool {
	diags := &c.resp.Diagnostics
	answer := h.get(ctx)
	if confirmClusterClaim(ctx, h, answer, c.observed.token, diags) && c.claim(h).confirmInputs(ctx, *answer.cluster, diags) {
		c.observed.rememberFailedExecution(*answer.cluster, answer.snapshot())
		return true
	}
	if answer.kind == clusterUnreadable || interruptedRun(ctx) {
		diags.AddError(takeoverStoppedSummary(nameCluster), takeoverStoppedDetail)
	}
	return false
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
	r.UID, r.TokenSent = observed.uid, observed.tokenConfigured
	r.recordCreateTag(observed)
	if !r.CompletedAt.IsZero() || keep && observed.createdHere && !observed.createSucceeded {
		r.Execution = observed.firstExecution
	}
	var saved types.String
	resp.Diagnostics.Append(resp.State.GetAttribute(ctx, path.Root(nameState), &saved)...)
	if observed.sawActive && saved.ValueString() != settledState {
		r.forget() // The failure came after the create.
		resp.Diagnostics.Append(builtClusterKey.set(ctx, resp.Private, observed.uid)...)
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("uid"), types.StringValue(observed.uid))...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root(ownedTokenDigestAttribute), tokenDigest(observed.token))...)
	resp.Diagnostics.Append(recordUID(ctx, resp.Private, observed.uid)...)
	resp.Diagnostics.Append(r.save(ctx, resp.Private)...)
	recordTokenDigest(ctx, resp.Private, &resp.State, &resp.Diagnostics)
}

func (r *createRecord) recordCreateTag(observed *clusterCreateObservation) {
	digest := tokenDigest(observed.token)
	if r.TagDigest == "" {
		r.TagDigest = digest
	}
	// The tag used for a UID takeover can be another state's configured
	// token, and the final read can observe a change to it.
	tokenless := !observed.tokenConfigured && tokenlessClusterTag(observed.token)
	r.Tokenless = tokenless && r.TagDigest == digest
	if tokenless && observed.createdHere && observed.token != "" && r.TagDigest == tokenDigest("") {
		r.Tokenless = true
		r.PendingGeneratedDigest = digest
	}
	if observed.tokenConfigured && observed.token != "" {
		r.OwnDigest = digest
	}
}
