package provider

import (
	"cmp"
	"context"
	"errors"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

type clusterCreateObservation struct {
	uid, state     string
	firstExecution string
	latest         clusterNow
	sawActive      bool
	createdHere    bool
	// A poll must prove the token before supplying a UID the create left out.
	token string
}

func (o *clusterCreateObservation) proves(c k0rdent.Cluster) bool {
	return o.token == "" || matchesCreateToken(o.token, createTokenOf(presentMap(c.Tags)))
}

func (o *clusterCreateObservation) see(c k0rdent.Cluster) {
	if uid := uidOf(c.Uid); o.uid == "" && o.proves(c) {
		o.uid = uid
	}
	o.latest = snapshotOfCluster(c)
	if o.firstExecution == "" && o.latest.uid == o.uid && o.latest.state == k0rdent.ClusterStateCreating &&
		o.latest.status == k0rdent.OperationStatusRunning {
		o.firstExecution = o.latest.execution
	}
	if state := stateString(c.State); state != "" {
		o.state = state
		o.sawActive = o.sawActive || state == string(k0rdent.ClusterStateActive)
	}
}

func (o *clusterCreateObservation) seeCreate(c k0rdent.Cluster) {
	o.uid = cmp.Or(o.uid, uidOf(c.Uid))
	o.see(c)
	if o.latest.uid == o.uid {
		o.firstExecution = cmp.Or(o.firstExecution, o.latest.execution)
	}
}

func clusterCreateLookup(h heldCluster, observed *clusterCreateObservation) func(context.Context, string) createLookup {
	return func(ctx context.Context, id string) createLookup {
		lookup := h
		lookup.id = id
		a := lookup.get(ctx)
		switch a.kind {
		case clusterGone:
			return createLookup{}
		case clusterUnbound:
			observed.see(*a.cluster)
			return createLookup{found: true, token: createTokenOf(presentMap(a.cluster.Tags)), uid: a.uid}
		default:
			return createLookup{resp: a.response, body: a.raw, err: a.transport}
		}
	}
}

func (r *clusterResource) finishClusterCreate(ctx context.Context, create convergingCreate, target clusterTarget, plan tfsdk.Plan, model clusterModel, observed *clusterCreateObservation, resp *resource.CreateResponse) {
	ctx = trackSent(ctx)
	run := create.run
	adoptOnly := model.AdoptOnly.ValueBool()
	if adoptOnly {
		run = func(ctx context.Context) (createOutcome, createdAs, diag.Diagnostics) {
			return adoptCluster(ctx, create)
		}
	}
	outcome, made, ds := run(ctx)
	resp.Diagnostics.Append(ds...)
	if observed.createdHere {
		noteSent(ctx, "create request")
	}
	if outcome == createFailed {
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
	h := heldCluster{r.meta.Client, target, made.id, observed.uid}
	var err error
	if !adoptOnly {
		err = r.waitForCluster(ctx, h, "the cluster to finish creating", observed.read(h))
	}
	var v createVerdict
	if err == nil {
		h.uid = observed.uid
		var m clusterModel
		record.UID = observed.uid
		intent := createReadbackIntent{state: observed.state, keep: keep, adopt: adoptOnly, created: observed.createdHere}
		m, v = r.clusterCreateReadback(ctx, h, model, createEvidence(record), intent)
		observed.uid = cmp.Or(observed.uid, m.uid)
		if v.project {
			resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
			record.UID = observed.uid
			record.observeTag(m.uid, m.createToken)
		}
	} else {
		created := observed.createdHere || !token
		prior := createRecord{UID: observed.uid, Execution: observed.firstExecution}
		event := stoppedCreateWait{err: err, latest: observed.latest, sawActive: observed.sawActive}
		advanced := advance(createEvidence(prior), event)
		v = initialCreateVerdict(event, advanced, keep, token, created, observed.state)
	}
	if v.clear {
		resp.State.Raw = tftypes.NewValue(resp.State.Raw.Type(), nil)
	}
	if v.state != "" {
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root(nameState), types.StringValue(v.state))...)
	}
	record.CompletedAt = v.failedAt
	resp.Diagnostics.Append(v.diagnostics...)
}

func (r *createRecord) saveClusterCreate(ctx context.Context, observed *clusterCreateObservation, keep bool, resp *resource.CreateResponse) {
	if observed.uid == "" || resp.State.Raw.IsNull() {
		return
	}
	r.UID, r.TokenSent = observed.uid, observed.token != ""
	if !r.CompletedAt.IsZero() || keep && observed.createdHere {
		r.Execution = observed.firstExecution
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("uid"), types.StringValue(observed.uid))...)
	resp.Diagnostics.Append(recordUID(ctx, resp.Private, observed.uid)...)
	resp.Diagnostics.Append(r.save(ctx, resp.Private)...)
}

func (o *clusterCreateObservation) read(h heldCluster) stateRead[k0rdent.Cluster] {
	return func(ctx context.Context) (*k0rdent.Cluster, *http.Response, []byte, error) {
		poll := h
		poll.uid = o.uid
		a := poll.get(ctx)
		// A token must name the UID before a poll can confirm readiness.
		if a.kind == clusterUnbound && o.token != "" && (a.uid == "" || !o.proves(*a.cluster)) {
			return nil, a.response, a.raw, a.identityError(ctx, "poll")
		}
		if a.accepted() {
			o.see(*a.cluster)
		}
		return a.pollResult(ctx, "poll")
	}
}

func addClusterIdentityError(ctx context.Context, diags *diag.Diagnostics) {
	diags.AddError("Could not confirm the cluster's identity", writtenSoFar(ctx)+" Plan again.")
}

func (r *clusterResource) clusterCreateReadback(ctx context.Context, h heldCluster, plan clusterModel, prior createEvidence, intent createReadbackIntent) (clusterModel, createVerdict) {
	answer := h.get(ctx)
	m, found, ds := r.projectAnswer(ctx, h.target, answer, plan, "readback", "read the cluster")
	if found && !ds.HasError() {
		users, reported, d := r.readSSHAccess(ctx, h.target, h.id, m.SSHAccess)
		ds.Append(d...)
		if reported && (!noSSHUsers(users) || noSSHUsers(m.SSHAccess)) {
			m.SSHAccess = users
		}
		m.SSHAccess = sshAccessWithoutUnknownCredentials(ctx, m.SSHAccess, &ds)
	}
	event := confirmedCreateReadback{now: answer.snapshot(), tokenMatched: true}
	advanced := advance(prior, event)
	intent.state = cmp.Or(m.State.ValueString(), intent.state)
	return m, readbackVerdict(h.id, intent, m.failed, ds, event, advanced)
}

// reportClusterIdentityError is resumable's identityError for a cluster.
func reportClusterIdentityError(ctx context.Context, err error, diags *diag.Diagnostics) bool {
	var identity *clusterIdentityError
	if !errors.As(err, &identity) {
		return false
	}
	addClusterIdentityError(ctx, diags)
	return true
}

// finishPending finishes, under the create's timeout, a create an earlier
// apply stopped waiting for: a kept cluster with no confirmed state, or one
// whose own pending create was last read `failed`, before the rest of the
// update, and one still `creating` when the plan only resumes. done says the
// Update ends here. The resumable it answers finishes the wait a plan
// promised for an Update that sends nothing. It resumes from the Update's own
// request, since recordObserved and confirm rewrite its State and the last
// resume reads it. After a resume that proved the create failed, the rest of
// a mixed plan still goes, so the result matches the plan, but the failure
// window isn't waited out a second time, and from there a refusal keeps the
// settled readback, never the plan-overlaid result.
func (u *clusterUpdate) finishPending(ctx context.Context) (resumed resumable[clusterModel], done bool) {
	r, h, plan, resp := u.r, u.h, u.plan, u.resp
	failureWatch := u.failureWatch()
	classified := false
	resumed = resumable[clusterModel]{
		kind: nameCluster, resourceName: ResourceName(clusterResourceSuffix),
		timeout: plan.Timeouts.Create, fallback: clusterStates.timeout(r.meta.Wait),
		wait: func(ctx context.Context) error {
			what := "the cluster to finish creating"
			if u.state.State.ValueString() == failedState {
				what = "the cluster to come back from `failed`"
			}
			return r.waitForCluster(ctx, h, what, failureWatch.read(h))
		},
		read:           u.resumeRead,
		errorState:     u.resumeErrorState,
		waitsOutFailed: clusterWaitsOutFailed(plan.OnFailed.ValueString() != failedKept),
		identityError:  reportClusterIdentityError,
		resumeUnknown:  u.unconfirmed && u.state.State.IsNull(),
		replace:        failedAdvice(u.record.recoversUnattended(plan.OnCreateTimeout)),
		reportWait: func(err error) bool {
			event := stoppedCreateWait{err: err, latest: failureWatch.latest, sawActive: failureWatch.sawActive}
			advanced := advance(createEvidence(u.record), event)
			classified = u.record.pending() && advanced.finding == createProvenFailed
			u.record = advanced.record
			v := resumedFailureVerdict(event, advanced, classified, writtenSoFar(ctx), r.meta.Wait.ProvisionalFailureWindow)
			resp.Diagnostics.Append(v.diagnostics...)
			return len(v.diagnostics) != 0
		},
	}

	if u.unconfirmed || u.record.pending() && u.state.State.ValueString() == failedState {
		resumed.finish(ctx, *u.req, resp)
		if resp.Diagnostics.HasError() || onlyResume(u.req.Plan.Raw, u.req.State.Raw) {
			return resumed, true
		}
		if classified {
			resumed.waitsOutFailed = nil
		}
		u.recordObserved(ctx)
		if !u.confirm(ctx) {
			return resumed, true
		}
	}
	return resumed, resumed.resume(ctx, *u.req, resp)
}

// failureWatch follows the resumed wait's reads for the create's failure,
// from the pending create's own execution.
func (u *clusterUpdate) failureWatch() *clusterCreateObservation {
	watch := &clusterCreateObservation{uid: u.h.uid, createdHere: true}
	if u.record.pending() {
		watch.firstExecution = u.record.Execution
	}
	return watch
}

// resumeRead is the resume's readback. A read of the held cluster becomes the
// latest read, and one with no lifecycle state confirms nothing.
func (u *clusterUpdate) resumeRead(ctx context.Context) (clusterModel, bool, diag.Diagnostics) {
	a := u.h.get(ctx)
	got, readback, diags := u.r.projectAnswer(ctx, u.h.target, a, u.observed, "readback", "read the cluster")
	if a.kind == clusterSame && got.State.IsNull() {
		diags.AddError("Could not confirm the resumed cluster is ready",
			"The cluster read returned no lifecycle state. Nothing was written. Plan again to retry readiness.")
	}
	if readback && !diags.HasError() {
		u.observed = got
	}
	return got, readback, diags
}

// resumeErrorState is the state a stopped resume leaves: the plan over the
// latest read.
func (u *clusterUpdate) resumeErrorState(ctx context.Context, st *tfsdk.State) diag.Diagnostics {
	var diags diag.Diagnostics
	diags.Append(st.Set(ctx, clusterUpdateResult(u.plan, u.observed))...)
	return diags
}
