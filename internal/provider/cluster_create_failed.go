package provider

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// The reason comes from the read that found the failure, since the cluster may
// already be gone by the time the wait is reported.
type failedClusterWait struct {
	error
	reason string
	// undated reports that the last read doesn't show how long ago the
	// platform failed the cluster.
	undated bool
}

func (e failedClusterWait) Unwrap() error { return e.error }

const clusterCreateWaitSummary = "The cluster did not become active"

type createVerdict struct {
	clear, project, resume, replace bool
	unresolved                      bool
	// readCut reports a final read the run's interrupt cut short with
	// nothing adverse received. See clusterCreateObservation.cutReadback.
	readCut bool
	// rejected reports a final read that received another object under the
	// held ID. See rejectedReadback.
	rejected bool
	// failedRead reports a wait or final read that ended in a read error, so
	// nothing shows the cluster failed.
	failedRead bool
	state      string
	// failure is what the platform says about a failed cluster.
	failure string
	// failedAt is set when the provider confirms that creation failed.
	// cancelled indicates whether cancellation ended the operation.
	failedAt    time.Time
	cancelled   bool
	diagnostics diag.Diagnostics
}

type createEvidence createRecord

type createEvent interface {
	kind(createRecord) createEventKind
	snapshot() clusterNow
}

type acceptedCreateReply struct{ now clusterNow }

func (e acceptedCreateReply) kind(record createRecord) createEventKind {
	if !createUIDMatches(record, e.now.uid) {
		return createEventUnknown
	}
	return createEventAccepted
}

func (e acceptedCreateReply) snapshot() clusterNow { return e.now }

type claimedCreateReply struct{ uid string }

func (e claimedCreateReply) kind(record createRecord) createEventKind {
	if !createUIDMatches(record, e.uid) {
		return createEventUnknown
	}
	return createEventClaimed
}

func (e claimedCreateReply) snapshot() clusterNow { return clusterNow{uid: e.uid} }

type heldCreatePoll struct {
	now          clusterNow
	tokenMatched bool
}

func (e heldCreatePoll) kind(record createRecord) createEventKind {
	return observationCreateKind(record, e.now, e.tokenMatched, true)
}

func (e heldCreatePoll) snapshot() clusterNow { return e.now }

type stoppedCreateWait struct {
	err       error
	latest    clusterNow
	sawActive bool
}

func (e stoppedCreateWait) kind(record createRecord) createEventKind {
	var failed failedClusterWait
	switch {
	case !errors.As(e.err, &failed):
		if refusedByPlatform(e.err) {
			return createEventUnknown
		}
	case !ownCreateFailure(record, e.latest, e.sawActive):
		return createEventFailed
	case failedWhenStopped(e.err):
		return createEventFailureWindowOpen
	default:
		return createEventFailureProven
	}
	return createEventStopped
}

func (e stoppedCreateWait) snapshot() clusterNow { return e.latest }

type confirmedCreateReadback struct {
	now          clusterNow
	tokenMatched bool
	// another reports an answer naming another object under the held ID:
	// another UID, or a body the identity checks refused.
	another bool
}

func (e confirmedCreateReadback) kind(record createRecord) createEventKind {
	return observationCreateKind(record, e.now, e.tokenMatched, false)
}

func (e confirmedCreateReadback) snapshot() clusterNow { return e.now }

type createFinding uint8

const (
	createNoEvidence createFinding = iota
	createHeld
	createPending
	createProvenFailed
	createIdentityUnconfirmed
	createActive
	createFailureWindowOpen
	createFromEvidence
)

type createEventKind uint8

const (
	createEventUnknown createEventKind = iota
	createEventAccepted
	createEventClaimed
	createEventObserved
	createEventActive
	createEventCreating
	createEventStopped
	createEventFailed
	createEventFailureWindowOpen
	createEventFailureProven
	createEventKindCount
)

type evidenceResult struct {
	record  createRecord
	finding createFinding
	event   createEventKind
}

type createRecordRule func(createRecord, clusterNow) createRecord

type createTransition struct {
	record  createRecordRule
	finding createFinding
}

var createTransitions = [createEventKindCount]createTransition{
	createEventUnknown:           {keepCreateRecord, createIdentityUnconfirmed},
	createEventAccepted:          {acceptCreateRecord, createFromEvidence},
	createEventClaimed:           {bindCreateRecord, createFromEvidence},
	createEventObserved:          {bindCreateRecord, createFromEvidence},
	createEventActive:            {activateCreateRecord, createActive},
	createEventCreating:          {learnCreateRecord, createFromEvidence},
	createEventStopped:           {keepCreateRecord, createFromEvidence},
	createEventFailed:            {keepCreateRecord, createFromEvidence},
	createEventFailureWindowOpen: {keepCreateRecord, createFailureWindowOpen},
	createEventFailureProven:     {completeCreateRecord, createProvenFailed},
}

func advance(prior createEvidence, event createEvent) evidenceResult {
	record := createRecord(prior)
	kind := event.kind(record)
	transition := createTransitions[kind]
	record = transition.record(record, event.snapshot())
	finding := transition.finding
	if finding == createFromEvidence {
		finding = createEvidenceFinding(record)
	}
	return evidenceResult{record: record, finding: finding, event: kind}
}

func createUIDMatches(record createRecord, uid string) bool {
	return uid != "" && cmp.Or(record.UID, uid) == uid
}

type observationCreateKey struct {
	identified, active, creating bool
}

var observationCreateKinds = map[observationCreateKey]createEventKind{
	{identified: true, active: false, creating: false}: createEventObserved,
	{identified: true, active: false, creating: true}:  createEventCreating,
	{identified: true, active: true, creating: false}:  createEventActive,
	{identified: true, active: true, creating: true}:   createEventActive,
}

func observationCreateKind(record createRecord, now clusterNow, tokenMatched, learnExecution bool) createEventKind {
	identified := now.found && (record.UID != "" || tokenMatched) && createUIDMatches(record, now.uid)
	creating := learnExecution && record.Execution == "" && now.state == k0rdent.ClusterStateCreating && now.status == k0rdent.OperationStatusRunning
	return observationCreateKinds[observationCreateKey{identified, now.state == k0rdent.ClusterStateActive, creating}]
}

func keepCreateRecord(record createRecord, _ clusterNow) createRecord { return record }

func bindCreateRecord(record createRecord, now clusterNow) createRecord {
	record.UID = now.uid
	return record
}

func acceptCreateRecord(record createRecord, now clusterNow) createRecord {
	record.UID = now.uid
	if !record.failed() || record.Execution != now.execution {
		record.forget()
		record.Execution = now.execution
	}
	return record
}

func learnCreateRecord(record createRecord, now clusterNow) createRecord {
	record.UID, record.Execution = now.uid, now.execution
	return record
}

func activateCreateRecord(record createRecord, now clusterNow) createRecord {
	record.UID = now.uid
	record.forgetFailure()
	return record
}

func completeCreateRecord(record createRecord, now clusterNow) createRecord {
	record.end(now)
	return record
}

func createEvidenceFinding(record createRecord) createFinding {
	switch {
	case record.failed():
		return createProvenFailed
	case record.pending():
		return createPending
	case record.UID != "":
		return createHeld
	default:
		return createNoEvidence
	}
}

var failedCreateEvents = [createEventKindCount]bool{
	createEventFailed:            true,
	createEventFailureWindowOpen: true,
	createEventFailureProven:     true,
}

type initialCreateStopKind uint8

const (
	initialCreateNotStopped initialCreateStopKind = iota
	initialCreateStoppedKept
	initialCreateStoppedTainted
	initialCreateStoppedRunning
	// initialCreateStoppedResumable keeps an interrupted create only when
	// its UID was verified. Without one, the row is tainted as before.
	initialCreateStoppedResumable
)

type initialCreateStopKey struct {
	stopped, keep, token, interrupted bool
}

var initialCreateStopKinds = map[initialCreateStopKey]initialCreateStopKind{
	{stopped: true, keep: false, token: false, interrupted: false}: initialCreateStoppedRunning,
	{stopped: true, keep: false, token: false, interrupted: true}:  initialCreateStoppedResumable,
	{stopped: true, keep: false, token: true, interrupted: false}:  initialCreateStoppedTainted,
	{stopped: true, keep: false, token: true, interrupted: true}:   initialCreateStoppedKept,
	{stopped: true, keep: true, token: false, interrupted: false}:  initialCreateStoppedKept,
	{stopped: true, keep: true, token: false, interrupted: true}:   initialCreateStoppedKept,
	{stopped: true, keep: true, token: true, interrupted: false}:   initialCreateStoppedKept,
	{stopped: true, keep: true, token: true, interrupted: true}:    initialCreateStoppedKept,
}

func initialCreateVerdict(event stoppedCreateWait, advanced evidenceResult, keep, token, created bool, state string) (v createVerdict) {
	var identity *clusterIdentityError
	stopped := initialCreateStopKinds[initialCreateStopKey{stillRunning(event.err), keep, token, waitInterrupted(event.err)}]
	switch {
	case state == stateDeleting || state == deletedState:
		return tearingDownCluster(state)
	case failedCreateEvents[advanced.event]:
		return failedCreateVerdict(event, advanced, keep, created, created && advanced.finding == createProvenFailed)
	case advanced.record.UID == "" && errors.As(event.err, &identity):
		v.clear = true
		addAdvisedError(&v.diagnostics, "Could not confirm the cluster's identity",
			"State records no cluster. The next plan with the same configuration checks the create token again and can still refuse adoption.", event.err)
	case stopped == initialCreateStoppedKept, stopped == initialCreateStoppedResumable && advanced.record.UID != "":
		last, warning := stoppedCreateWarning(event.err)
		return createVerdict{state: last, diagnostics: diag.Diagnostics{warning}}
	case stopped == initialCreateStoppedTainted:
		v.diagnostics.AddError("The cluster is still being created", waitErrorDetail(event.err)+
			"\n\nNothing was cancelled or deleted. Terraform taints the cluster. "+replacementRisk(nameCluster)+" "+
			"To keep this current row, run `terraform untaint <address>` before applying. For future timeouts, set `on_create_timeout = \"keep\"`. Raise `timeouts.create` if this happens often.")
	case stopped == initialCreateStoppedRunning, stopped == initialCreateStoppedResumable:
		addCreateStillRunning(&v.diagnostics, nameCluster, ResourceName(clusterResourceSuffix), event.err, true)
	default:
		var diagnostics diag.Diagnostics
		addWaitError(&diagnostics, clusterCreateWaitSummary, event.err)
		v = uncertainCreate(advanced.record.UID, state, keep, diagnostics)
		v.failedRead = state != failedState && !errors.As(event.err, &identity) && failedReadOf(event.err)
	}
	return v
}

type createReadbackIntent struct {
	verifiedSSH              *[]k0rdent.SshUser
	state                    string
	keep, created, succeeded bool
	durableToken             bool
	sawActive                bool
}

func readbackVerdict(id string, received receivedReadback, diagnostics diag.Diagnostics) createVerdict {
	intent, event := received.intent, received.event
	uid := received.advanced.record.UID
	if diagnostics.HasError() {
		// A teardown or failure the GET received for this create's cluster
		// decides it, even when a read after the GET, such as the VPC
		// lookup, failed or was cut by an interrupt.
		if v, ok := received.verdict(); ok && event.now.uid != "" && event.now.uid == uid {
			return v
		}
		if event.another {
			return rejectedReadback(diagnostics, intent.durableToken)
		}
		v := uncertainCreate(uid, intent.state, intent.keep, diagnostics)
		v.failedRead = true
		return v
	}
	diagnostics = slices.Clone(diagnostics)
	if v, ok := received.verdict(); ok && event.now.found {
		return v
	}
	switch {
	case !event.now.found:
		diagnostics.AddError("The new cluster could not be read back", fmt.Sprintf("`createCluster` reported %q as created but reading it answered 404.", id))
	case event.now.state == k0rdent.ClusterStateActive:
		return createVerdict{project: true, diagnostics: diagnostics}
	case intent.created && intent.sawActive && uid != "" && event.now.uid == uid && event.now.state == k0rdent.ClusterStateUpdating:
		diagnostics.Append(updatingReadbackWarning(nameCluster))
		// The create stays unfinished, so the next plan waits for the same cluster.
		return createVerdict{project: true, unresolved: true, diagnostics: diagnostics}
	default:
		diagnostics.AddError(clusterCreateWaitSummary, fmt.Sprintf("The cluster readback reports %q.", event.now.state))
	}
	return uncertainCreate(uid, intent.state, intent.keep, diagnostics)
}

type receivedReadback struct {
	intent   createReadbackIntent
	failure  failedRead
	resp     *http.Response
	event    confirmedCreateReadback
	advanced evidenceResult
}

func (r receivedReadback) verdict() (createVerdict, bool) {
	now := r.event.now
	switch {
	case !now.found:
		return createVerdict{}, false
	case now.state == k0rdent.ClusterStateDeleting || now.state == k0rdent.ClusterStateDeleted:
		return tearingDownCluster(string(now.state)), true
	case now.state == k0rdent.ClusterStateFailed:
		err := fmt.Errorf("the cluster reads `failed`%s", r.failure.Detail)
		err = withCapacityRecovery(err, clusterResourceSuffix, r.failure.Reason, r.resp)
		failed := failedClusterWait{error: err, reason: r.failure.Reason}
		stopped := stoppedCreateWait{err: failed, latest: now, sawActive: r.intent.succeeded}
		return failedCreateVerdict(stopped, r.advanced, r.intent.keep, r.intent.created, false), true
	}
	return createVerdict{}, false
}

func tearingDownCluster(state string) (v createVerdict) {
	v.state = state
	v.diagnostics.AddError("The unfinished cluster create is being torn down", fmt.Sprintf("The platform reports the cluster as %q. Don't send another delete. Plan again after the cluster answers 404.", state))
	return v
}

// rejectedReadback is the verdict of a final read that received another
// object under the held ID (ClusterCreate RejectReadback). It's the identity
// error under every `on_create_timeout`, and whether or not the run was
// interrupted: the answer arrived in full, so nothing about the cluster is
// unsettled. With a durable create token the row is cleared, since the next
// apply reads the ID first and claims the cluster only by that token, as a
// claim's rejection already does. A kept row would be tainted, and its
// replacement could delete this create's cluster. Without a durable token
// nothing could claim the cluster again, so the row keeps its ID and UID for
// Terraform to taint, and the error says how to keep it.
func rejectedReadback(diagnostics diag.Diagnostics, durableToken bool) createVerdict {
	v := createVerdict{rejected: true, clear: durableToken}
	advice := rejectedReadbackKeepsUID
	if durableToken {
		advice = "Terraform " + rejectedReadbackClears
	}
	v.diagnostics = withErrorsAdvised(diagnostics, func(diag.Diagnostic) bool { return true }, advice)
	return v
}

var rejectedReadbackKeepsUID = "State keeps the UID this create verified, and Terraform marks the cluster tainted. " +
	"If a refresh reads that UID under the ID again, the cluster is this create's. " +
	untaintAdvice(nameCluster, ResourceName(clusterResourceSuffix))

func uncertainCreate(uid, state string, keep bool, diagnostics diag.Diagnostics) createVerdict {
	if !keep || uid == "" {
		return createVerdict{diagnostics: diagnostics}
	}
	v := createVerdict{state: state, unresolved: true}
	last := "The platform hasn't reported a lifecycle state."
	if state != "" {
		last = fmt.Sprintf("The last observed lifecycle state was `%s`.", state)
	}
	if state == string(k0rdent.ClusterStateActive) {
		v.state = "" // Stale readiness must not satisfy an active postcondition.
	}
	for _, d := range diagnostics.Errors() {
		v.diagnostics.AddWarning("Could not confirm the cluster after create", redactDiagnosticText(d.Summary()+": "+d.Detail())+
			"\n\n"+last+" State records the cluster UID untainted. This cluster wasn't deleted. Plan again to refresh it. To fail the run instead, require `self.state == \"active\"` in a postcondition.")
	}
	v.diagnostics.Append(diagnostics.Warnings()...)
	return v
}

func ownCreateFailure(record createRecord, latest clusterNow, sawActive bool) bool {
	if !record.pending() || sawActive {
		return false
	}
	record.end(latest)
	return record.matches(latest)
}

const failedCreateSummary = "The platform failed the cluster create"

// failedCreateReplaced is what follows a create that provably failed.
const failedCreateReplaced = "State records the failure, and the next plan replaces the cluster while it's still `failed`. " +
	"Nothing was changed or deleted. To keep the cluster as it is, set `on_failed = \"keep\"`."

const createFailurePostcondition = " Use a `self.state == \"active\"` postcondition to fail the run when the cluster isn't ready."

func failedCreateVerdict(event stoppedCreateWait, advanced evidenceResult, keep, created, proven bool) (v createVerdict) {
	v.state, v.failure = failedState, waitErrorDetail(event.err)
	// A takeover keeps a failed cluster whatever `on_create_timeout` says, since
	// this run didn't create it. The next plan decides whether to replace it.
	if created && !keep || advanced.record.UID == "" {
		addAdvisedError(&v.diagnostics, clusterCreateWaitSummary, "This cluster wasn't deleted. Terraform marks the cluster tainted. A replacement can destroy it. To keep the cluster, set `on_failed = \"keep\"` and run `terraform untaint <address>` before applying. To only remove it, run `terraform destroy`.", event.err)
		return v
	}
	next := "The next normal apply can wait again if the cluster remains failed and `on_failed` allows recovery. Automatic replacement requires proof that the create failed, including the UID, execution ID and completion time."
	if proven {
		v.failedAt, v.cancelled = advanced.record.CompletedAt, advanced.record.Cancelled
		next = "The next plan replaces the cluster while it's still `failed`, unless `on_failed` is `keep`."
	}
	summary := failedCreateSummary
	if !created {
		summary = "The adopted cluster is failed"
	} else if event.sawActive {
		summary = "The cluster reported failure after becoming active"
	}
	v.diagnostics.AddWarning(summary, waitErrorDetail(event.err)+"\n\nState records the cluster untainted. This cluster wasn't deleted. "+next+createFailurePostcondition)
	return v
}

// resumedFailure is what the verdict on a resumed create needs besides the
// evidence.
type resumedFailure struct {
	sent   string
	window time.Duration
	// kept is `on_failed = "keep"`, which records a failed cluster as it is.
	kept bool
	// timeout is this run's `timeouts.create`, and needed is one that lasts for
	// the whole window from the first read.
	timeout, needed time.Duration
}

func resumedFailureVerdict(event stoppedCreateWait, advanced evidenceResult, newlyProven bool, how resumedFailure) (v createVerdict) {
	var failed failedClusterWait
	switch {
	case advanced.finding == createIdentityUnconfirmed:
		addAdvisedError(&v.diagnostics, "The cluster was deleted while its create was waited for",
			how.sent+" Plan again with the same configuration: once the platform answers 404 for the cluster, the plan creates it again.", event.err)
	case advanced.finding == createProvenFailed && !newlyProven:
	case advanced.finding == createFailureWindowOpen:
		_ = errors.As(event.err, &failed)
		stopped := "this run's create timeout ended first"
		if waitInterrupted(event.err) {
			stopped = "this run was interrupted first"
		}
		if failed.undated && !waitInterrupted(event.err) && how.timeout < how.needed {
			v.diagnostics.AddError(failedCreateSummary, waitErrorDetail(failed)+"\n\n"+
				fmt.Sprintf("The provider hasn't recorded a failed create: %s, and the platform's answer doesn't show how long ago the create failed. "+
					"The cluster must stay `failed` for %s while one apply watches it. Nothing was deleted. Another apply with the same `timeouts.create` ends the same way. "+
					"To replace the cluster, set `timeouts.create` to `%s` or more and apply. If the cluster stays `failed`, that apply records the failure and ends with an error, and the next plan replaces the cluster. "+
					"To delete the cluster instead, run `terraform destroy`.", stopped, shortDuration(how.window), shortDuration(how.needed)))
			return v
		}
		v.diagnostics.AddError(failedCreateSummary, waitErrorDetail(failed)+"\n\n"+
			fmt.Sprintf("The provider hasn't recorded a failed create: %s. The cluster must stay `failed` for %s after the operation completed. Nothing was deleted. "+
				"Plan again with the same configuration. After that window, the plan replaces the cluster if it's still `failed`.", stopped, shortDuration(how.window)))
	case advanced.finding == createProvenFailed:
		_ = errors.As(event.err, &failed)
		v.failedAt = advanced.record.CompletedAt
		if how.kept {
			v.diagnostics.AddWarning(failedCreateSummary, waitErrorDetail(failed)+
				"\n\n`on_failed` is `keep`, so state records the cluster as it is. Nothing was deleted."+createFailurePostcondition)
			return v
		}
		v.diagnostics.AddError(failedCreateSummary, waitErrorDetail(failed)+"\n\n"+failedCreateReplaced)
	}
	return v
}

var clusterTenantState = tenantState{noun: nameCluster,
	loses: "Deleting the old cluster removes its nodes and workloads. Check whether the plan creates or destroys first.",
	letsThrough: func(ctx context.Context, p path.Path, private privateState) bool {
		return p.Equal(failedCreateReplacementPath) && loadCreateRecord(ctx, private, heldUID(ctx, private)).failed()
	}}
