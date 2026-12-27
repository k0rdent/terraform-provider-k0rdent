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
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

type clusterCreateObservation struct {
	uid, state     string
	firstExecution string
	latest         clusterNow
	sawActive      bool
	createdHere    bool
	token          string
	durableToken   bool
}

func (o *clusterCreateObservation) proves(c cluster.Observation) bool {
	return o.token == "" || matchesCreateToken(o.token, createTokenOf(presentMap(c.Tags)))
}

func (o *clusterCreateObservation) see(c k0rdent.Cluster) {
	o.seeObservation(cluster.FromWire(c))
}

func (o *clusterCreateObservation) seeObservation(c cluster.Observation) {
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

func (o *clusterCreateObservation) seeCreate(c cluster.Observation) {
	o.uid = cmp.Or(o.uid, uidOf(c.Uid))
	o.seeObservation(c)
	if o.latest.uid == o.uid {
		o.firstExecution = cmp.Or(o.firstExecution, o.latest.execution)
	}
}

func (o *clusterCreateObservation) recordCreateAnswer(id string, result behavior.Result[cluster.Observation], sendErr error,
	timeoutID func(*http.Response, []byte) string) createAnswer {
	created, response, raw, err := sdkResult(result, sendErr)
	if created == nil && statusOf(response) == http.StatusCreated {
		return createAnswer{err: sendErr}
	}
	a := createAnswer{resp: response, body: raw, err: err}
	if created != nil {
		a.id, a.uid = created.Id, uidOf(created.Uid)
		if a.id == "" || a.id == id {
			o.seeCreate(*created)
		}
	}
	if a.err == nil {
		o.createdHere = statusOf(a.resp)/100 == 2 || timeoutID(a.resp, a.body) == id
	}
	return a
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
			observed.seeObservation(*a.cluster)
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
	r.UID, r.TokenSent = observed.uid, observed.durableToken
	if !r.CompletedAt.IsZero() || keep && observed.createdHere {
		r.Execution = observed.firstExecution
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("uid"), types.StringValue(observed.uid))...)
	resp.Diagnostics.Append(recordUID(ctx, resp.Private, observed.uid)...)
	resp.Diagnostics.Append(r.save(ctx, resp.Private)...)
}

func (o *clusterCreateObservation) read(h heldCluster) stateRead[cluster.Observation] {
	return func(ctx context.Context) (*cluster.Observation, *http.Response, []byte, error) {
		poll := h
		poll.uid = o.uid
		a := poll.get(ctx)
		if a.kind == clusterUnbound && o.token != "" && (a.uid == "" || !o.proves(*a.cluster)) {
			return nil, a.response, a.raw, a.identityError(ctx, "poll")
		}
		if a.accepted() {
			o.seeObservation(*a.cluster)
		}
		return a.pollResult(ctx, "poll")
	}
}

func (r *clusterResource) clusterCreateReadback(ctx context.Context, h heldCluster, plan clusterModel, prior createEvidence, intent createReadbackIntent) (clusterModel, createVerdict) {
	answer := h.get(ctx)
	m, found, ds := r.projectAnswer(ctx, h.target, answer, plan, "readback", "read the cluster", !intent.adopt)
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
	return m, readbackVerdict(h.id, intent, m.failed, answer.response, ds, event, advanced)
}

func reportClusterIdentityError(ctx context.Context, err error, diags *diag.Diagnostics) bool {
	var identity *clusterIdentityError
	if !errors.As(err, &identity) {
		return false
	}
	addClusterIdentityError(ctx, diags)
	return true
}

func (u *clusterUpdate) finishPending(ctx context.Context) (resumed resumable[clusterModel], done bool) {
	r, plan, resp := u.r, u.plan, u.resp
	failureWatch := u.failureWatch()
	classified := false
	resumed = resumable[clusterModel]{
		kind: nameCluster, resourceName: ResourceName(clusterResourceSuffix),
		timeout: plan.Timeouts.Create, fallback: clusterStates.timeout(r.meta.Wait),
		wait: func(ctx context.Context) error {
			return u.waitForCreateRecovery(ctx, failureWatch)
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

func (u *clusterUpdate) waitForCreateRecovery(ctx context.Context, watch *clusterCreateObservation) error {
	what := "the cluster to finish creating"
	if u.state.State.ValueString() == failedState {
		what = "the cluster to come back from `failed`"
	}
	err := u.r.waitForCluster(ctx, u.h, what, watch.read(u.h))
	var failed failedClusterWait
	if u.plan.OnCreateTimeout.ValueString() == createTimeoutKeeps && u.h.uid != "" &&
		errors.As(err, &failed) && failed.reason == string(k0rdent.StateReasonCANCELLED) &&
		onlyResume(u.req.Plan.Raw, u.req.State.Raw) {
		u.resp.Diagnostics.AddWarning("The cluster create was cancelled", waitErrorDetail(err)+
			"\n\nThe cluster stays in state. The next plan keeps it as cancelled."+createFailurePostcondition)
		return nil
	}
	return err
}

func (u *clusterUpdate) failureWatch() *clusterCreateObservation {
	watch := &clusterCreateObservation{uid: u.h.uid, createdHere: true}
	if u.record.pending() {
		watch.firstExecution = u.record.Execution
	}
	return watch
}

func (u *clusterUpdate) resumeRead(ctx context.Context) (clusterModel, bool, diag.Diagnostics) {
	a := u.h.get(ctx)
	got, readback, diags := u.r.projectAnswer(ctx, u.h.target, a, u.observed, "readback", "read the cluster", true)
	if a.kind == clusterSame && got.State.IsNull() {
		diags.AddError("Could not confirm the resumed cluster is ready",
			"The cluster read returned no lifecycle state. Nothing was written. Plan again to retry readiness.")
	}
	if readback && !diags.HasError() {
		u.observed = got
	}
	return got, readback, diags
}

func (u *clusterUpdate) resumeErrorState(ctx context.Context, st *tfsdk.State) diag.Diagnostics {
	var diags diag.Diagnostics
	diags.Append(st.Set(ctx, clusterUpdateResult(u.plan, u.observed))...)
	return diags
}
