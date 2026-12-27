package provider

import (
	"cmp"
	"context"
	"errors"
	"fmt"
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
}

func (e failedClusterWait) Unwrap() error { return e.error }

const clusterCreateWaitSummary = "The cluster did not become active"

// The replacement guard exempts only this computed path.
var failedCreateReplacementPath = path.Root(nameState)

type createVerdict struct {
	clear, project, resume, replace bool
	state                           string
	failedAt                        time.Time
	diagnostics                     diag.Diagnostics
}

type createEvidence createRecord

// createEvent is the evidence one create reply or observation adds.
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

type createTransitionKey struct {
	evidence createFinding
	event    createEventKind
}

var createTransitions = [createEventKindCount][4]createTransition{
	createEventUnknown: {
		{keepCreateRecord, createIdentityUnconfirmed},
		{keepCreateRecord, createIdentityUnconfirmed},
		{keepCreateRecord, createIdentityUnconfirmed},
		{keepCreateRecord, createIdentityUnconfirmed},
	},
	createEventAccepted: {
		{acceptCreateRecord, createFromEvidence},
		{acceptCreateRecord, createFromEvidence},
		{acceptCreateRecord, createFromEvidence},
		{acceptCreateRecord, createFromEvidence},
	},
	createEventClaimed: {
		{bindCreateRecord, createFromEvidence},
		{bindCreateRecord, createFromEvidence},
		{bindCreateRecord, createFromEvidence},
		{bindCreateRecord, createFromEvidence},
	},
	createEventObserved: {
		{bindCreateRecord, createFromEvidence},
		{bindCreateRecord, createFromEvidence},
		{bindCreateRecord, createFromEvidence},
		{bindCreateRecord, createFromEvidence},
	},
	createEventActive: {
		{activateCreateRecord, createActive},
		{activateCreateRecord, createActive},
		{activateCreateRecord, createActive},
		{activateCreateRecord, createActive},
	},
	createEventCreating: {
		{learnCreateRecord, createFromEvidence},
		{learnCreateRecord, createFromEvidence},
		{learnCreateRecord, createFromEvidence},
		{learnCreateRecord, createFromEvidence},
	},
	createEventStopped: {
		{keepCreateRecord, createFromEvidence},
		{keepCreateRecord, createFromEvidence},
		{keepCreateRecord, createFromEvidence},
		{keepCreateRecord, createFromEvidence},
	},
	createEventFailed: {
		{keepCreateRecord, createFromEvidence},
		{keepCreateRecord, createFromEvidence},
		{keepCreateRecord, createFromEvidence},
		{keepCreateRecord, createFromEvidence},
	},
	createEventFailureWindowOpen: {
		{keepCreateRecord, createFailureWindowOpen},
		{keepCreateRecord, createFailureWindowOpen},
		{keepCreateRecord, createFailureWindowOpen},
		{keepCreateRecord, createFailureWindowOpen},
	},
	createEventFailureProven: {
		{completeCreateRecord, createProvenFailed},
		{completeCreateRecord, createProvenFailed},
		{completeCreateRecord, createProvenFailed},
		{completeCreateRecord, createProvenFailed},
	},
}

func advance(prior createEvidence, event createEvent) evidenceResult {
	record := createRecord(prior)
	if event == nil {
		return evidenceResult{record: record, finding: createIdentityUnconfirmed, event: createEventUnknown}
	}
	key := createTransitionKey{evidence: createEvidenceFinding(record), event: event.kind(record)}
	if key.event >= createEventKindCount {
		key.event = createEventUnknown
	}
	transition := createTransitions[key.event][key.evidence]
	record = transition.record(record, event.snapshot())
	finding := transition.finding
	if finding == createFromEvidence {
		finding = createEvidenceFinding(record)
	}
	return evidenceResult{record: record, finding: finding, event: key.event}
}

func createUIDMatches(record createRecord, uid string) bool {
	return uid != "" && cmp.Or(record.UID, uid) == uid
}

type observationCreateKey struct {
	identified, active, creating bool
}

var observationCreateKinds = map[observationCreateKey]createEventKind{
	{identified: false, active: false, creating: false}: createEventUnknown,
	{identified: false, active: false, creating: true}:  createEventUnknown,
	{identified: false, active: true, creating: false}:  createEventUnknown,
	{identified: false, active: true, creating: true}:   createEventUnknown,
	{identified: true, active: false, creating: false}:  createEventObserved,
	{identified: true, active: false, creating: true}:   createEventCreating,
	{identified: true, active: true, creating: false}:   createEventActive,
	{identified: true, active: true, creating: true}:    createEventActive,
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
		record.Execution, record.CompletedAt = now.execution, time.Time{}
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
	record.CompletedAt = now.completed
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

func claimedCreateVerdict(adopt, created, token, keep bool, state string) (v createVerdict) {
	if !adopt && !created && token && !keep && state == failedState {
		v.diagnostics.AddError("The cluster matching the create token is already failed",
			"Nothing was recorded or deleted. Set `on_create_timeout = \"keep\"` to retain it on a normal apply. Also set `adopt_only = true` to record it before destroying it.")
	}
	return v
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
)

type initialCreateStopKey struct {
	stopped, keep, token, interrupted bool
}

var initialCreateStopKinds = map[initialCreateStopKey]initialCreateStopKind{
	{stopped: false, keep: false, token: false, interrupted: false}: initialCreateNotStopped,
	{stopped: false, keep: false, token: false, interrupted: true}:  initialCreateNotStopped,
	{stopped: false, keep: false, token: true, interrupted: false}:  initialCreateNotStopped,
	{stopped: false, keep: false, token: true, interrupted: true}:   initialCreateNotStopped,
	{stopped: false, keep: true, token: false, interrupted: false}:  initialCreateNotStopped,
	{stopped: false, keep: true, token: false, interrupted: true}:   initialCreateNotStopped,
	{stopped: false, keep: true, token: true, interrupted: false}:   initialCreateNotStopped,
	{stopped: false, keep: true, token: true, interrupted: true}:    initialCreateNotStopped,
	{stopped: true, keep: false, token: false, interrupted: false}:  initialCreateStoppedRunning,
	{stopped: true, keep: false, token: false, interrupted: true}:   initialCreateStoppedRunning,
	{stopped: true, keep: false, token: true, interrupted: false}:   initialCreateStoppedTainted,
	{stopped: true, keep: false, token: true, interrupted: true}:    initialCreateStoppedKept,
	{stopped: true, keep: true, token: false, interrupted: false}:   initialCreateStoppedKept,
	{stopped: true, keep: true, token: false, interrupted: true}:    initialCreateStoppedKept,
	{stopped: true, keep: true, token: true, interrupted: false}:    initialCreateStoppedKept,
	{stopped: true, keep: true, token: true, interrupted: true}:     initialCreateStoppedKept,
}

func initialCreateVerdict(event stoppedCreateWait, advanced evidenceResult, keep, token, created bool, state string) (v createVerdict) {
	var identity *clusterIdentityError
	stopped := initialCreateStopKinds[initialCreateStopKey{stillRunning(event.err), keep, token, waitInterrupted(event.err)}]
	switch {
	case failedCreateEvents[advanced.event]:
		return failedCreateVerdict(event, advanced, keep, created, created && advanced.finding == createProvenFailed)
	case advanced.record.UID == "" && errors.As(event.err, &identity):
		v.clear = true
		addAdvisedError(&v.diagnostics, "Could not confirm the cluster's identity",
			"State records no cluster. The next plan with the same configuration finds this create's cluster by its create token.", event.err)
	case stopped == initialCreateStoppedKept:
		last, warning := stoppedCreateWarning(event.err)
		return createVerdict{state: last, diagnostics: diag.Diagnostics{warning}}
	case stopped == initialCreateStoppedTainted:
		v.diagnostics.AddError("The cluster is still being created", createErrorText(event.err)+
			"\n\nNothing was cancelled or deleted. Terraform taints the cluster, so the next apply replaces it. `on_destroy_busy` controls whether that destroy cancels the operation or waits for it. "+
			"Set `on_create_timeout = \"keep\"` to keep a timed-out create untainted and wait for the same cluster on the next apply. Raise `timeouts.create` if this happens often.")
	case stopped == initialCreateStoppedRunning:
		addCreateStillRunning(&v.diagnostics, nameCluster, ResourceName(clusterResourceSuffix), event.err, true)
	default:
		var diagnostics diag.Diagnostics
		addWaitError(&diagnostics, clusterCreateWaitSummary, event.err)
		return uncertainCreate(advanced.record.UID, state, keep, diagnostics)
	}
	return v
}

type createReadbackIntent struct {
	state                string
	keep, adopt, created bool
}

func readbackVerdict(id string, intent createReadbackIntent, failure failedRead, diagnostics diag.Diagnostics, event confirmedCreateReadback, advanced evidenceResult) createVerdict {
	uid := advanced.record.UID
	if diagnostics.HasError() {
		return uncertainCreate(uid, intent.state, intent.keep, diagnostics)
	}
	diagnostics = slices.Clone(diagnostics)
	switch {
	case !event.now.found:
		diagnostics.AddError("The new cluster could not be read back", fmt.Sprintf("`createCluster` reported %q as created but reading it answered 404.", id))
	case intent.adopt || event.now.state == k0rdent.ClusterStateActive:
		return createVerdict{project: true, diagnostics: diagnostics}
	case event.now.state == k0rdent.ClusterStateFailed:
		failed := failedClusterWait{error: fmt.Errorf("the cluster reads `failed`%s", failure.Detail), reason: failure.Reason}
		stopped := stoppedCreateWait{err: failed, latest: event.now}
		return failedCreateVerdict(stopped, advanced, intent.keep, intent.created, false)
	default:
		diagnostics.AddError(clusterCreateWaitSummary, fmt.Sprintf("The cluster readback reports %q.", event.now.state))
	}
	return uncertainCreate(uid, intent.state, intent.keep, diagnostics)
}

func uncertainCreate(uid, state string, keep bool, diagnostics diag.Diagnostics) createVerdict {
	if !keep || uid == "" {
		return createVerdict{diagnostics: diagnostics}
	}
	v := createVerdict{state: state}
	last := "The platform hasn't reported a lifecycle state."
	if state != "" {
		last = fmt.Sprintf("The last observed lifecycle state was `%s`.", state)
	}
	if state == string(k0rdent.ClusterStateActive) {
		v.state = "" // Stale readiness must not satisfy an active postcondition.
	}
	for _, d := range diagnostics.Errors() {
		v.diagnostics.AddWarning("Could not confirm the cluster after create", redactDiagnosticText(d.Summary()+": "+d.Detail())+
			"\n\n"+last+" State records the cluster UID untainted. Nothing was deleted. Plan again to refresh it. To fail the run instead, require `self.state == \"active\"` in a postcondition.")
	}
	v.diagnostics.Append(diagnostics.Warnings()...)
	return v
}

func createErrorText(err error) string {
	return redactDiagnosticText(err.Error() + requestIDLine(requestIDIn(err)))
}

func ownCreateFailure(record createRecord, latest clusterNow, sawActive bool) bool {
	if !record.pending() || sawActive {
		return false
	}
	record.CompletedAt = latest.completed
	return record.matches(latest)
}

const failedCreateSummary = "The platform failed the cluster create"
const createFailurePostcondition = " Use a `self.state == \"active\"` postcondition to fail the run when the cluster isn't ready."

func failedCreateVerdict(event stoppedCreateWait, advanced evidenceResult, keep, created, proven bool) (v createVerdict) {
	var failed failedClusterWait
	_ = errors.As(event.err, &failed)
	v.state = failedState
	if !keep || advanced.record.UID == "" {
		addAdvisedError(&v.diagnostics, clusterCreateWaitSummary, "Nothing was deleted. Terraform marks the cluster tainted. The next apply plans to replace it. To only remove it, run `terraform destroy`.", event.err)
		return v
	}
	next := "The next normal apply can wait for it again if it still reads `failed`."
	switch {
	case failed.reason == string(k0rdent.StateReasonCANCELLED):
		next = "The next plan keeps it as cancelled."
	case proven:
		v.failedAt = advanced.record.CompletedAt
		next = "The next plan replaces it if the same create operation still reads `failed`, unless `on_failed` is `keep` or the plan is adopt-only."
	}
	summary := failedCreateSummary
	if !created {
		summary = "The adopted cluster is failed"
	}
	v.diagnostics.AddWarning(summary, createErrorText(event.err)+"\n\nState records the cluster untainted. Nothing was deleted. "+next+createFailurePostcondition)
	return v
}

func resumedFailureVerdict(event stoppedCreateWait, advanced evidenceResult, newlyProven bool, sent string, window time.Duration) (v createVerdict) {
	var failed failedClusterWait
	switch {
	case advanced.finding == createIdentityUnconfirmed:
		addAdvisedError(&v.diagnostics, "The cluster was deleted while its create was waited for",
			sent+" Plan again with the same configuration: once the platform answers 404 for the cluster, the plan creates it again.", event.err)
	case advanced.finding == createProvenFailed && !newlyProven:
	case advanced.finding == createFailureWindowOpen:
		_ = errors.As(event.err, &failed)
		stopped := "this run's create timeout ended first"
		if waitInterrupted(event.err) {
			stopped = "this run was interrupted first"
		}
		v.diagnostics.AddError(failedCreateSummary, redactDiagnosticText(failed.Error())+"\n\n"+
			fmt.Sprintf("The provider hasn't recorded a failed create: %s. The cluster must stay `failed` for %s after the operation completed. Nothing was deleted. "+
				"Plan again with the same configuration. After that window, apply records the failure without waiting, and the plan after it replaces the cluster.", stopped, shortDuration(window)))
	case advanced.finding == createProvenFailed:
		_ = errors.As(event.err, &failed)
		v.failedAt = advanced.record.CompletedAt
		v.diagnostics.AddWarning(failedCreateSummary, redactDiagnosticText(failed.Error())+"\n\nState records the cluster untainted with its UID and failed create operation. "+
			"Nothing was deleted. The next same-configuration plan replaces it."+createFailurePostcondition)
	}
	return v
}

var clusterTenantState = tenantState{noun: nameCluster,
	loses: "A cluster runs tenant workloads, and a replacement deletes it, its nodes and " +
		"everything scheduled on them before a new, empty cluster is created.",
	letsThrough: func(ctx context.Context, p path.Path, private privateState) bool {
		return p.Equal(failedCreateReplacementPath) && loadCreateRecord(ctx, private, heldUID(ctx, private)).failed()
	}}
