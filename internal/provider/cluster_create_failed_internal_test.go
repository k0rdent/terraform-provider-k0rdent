package provider

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

type createVerdictFixture struct {
	id, uid, state                    string
	readbackState, remoteDetail, sent string
	keep, token, created              bool
	sawActive, found                  bool
	err                               error
	diagnostics                       diag.Diagnostics
	failure                           failedRead
	record                            createRecord
	latest                            clusterNow
	onFailed, onCreateTimeout         types.String
	window                            time.Duration
	groupReads                        int // How often the plan asked for the group advice, which reads the cluster.
}

func initialCreateReport(f *createVerdictFixture) createVerdict {
	prior := f.record
	prior.UID = f.uid
	event := stoppedCreateWait{err: f.err, latest: f.latest, sawActive: f.sawActive}
	advanced := advance(createEvidence(prior), event)
	return initialCreateVerdict(event, advanced, f.keep, f.token, f.created, f.state)
}

func readbackCreateReport(f *createVerdictFixture) createVerdict {
	event := confirmedCreateReadback{now: clusterNow{found: f.found, uid: f.uid, state: k0rdent.ClusterState(f.readbackState)}, tokenMatched: true}
	advanced := advance(createEvidence(f.record), event)
	state := cmp.Or(f.readbackState, f.state)
	intent := createReadbackIntent{state: state, keep: f.keep, created: f.created}
	return readbackVerdict(f.id, receivedReadback{intent: intent, failure: f.failure, event: event, advanced: advanced}, f.diagnostics)
}

func resumedCreateReport(f *createVerdictFixture) createVerdict {
	event := stoppedCreateWait{err: f.err, latest: f.latest, sawActive: f.sawActive}
	advanced := advance(createEvidence(f.record), event)
	newlyProven := f.record.pending() && advanced.finding == createProvenFailed
	return resumedFailureVerdict(event, advanced, newlyProven,
		resumedFailure{sent: f.sent, window: f.window, kept: f.onFailed.ValueString() == failedKept})
}

func plannedCreateReport(f *createVerdictFixture) createVerdict {
	event := heldCreatePoll{now: f.latest, tokenMatched: true}
	policy := failedCreatePlanPolicy{onFailed: f.onFailed, onCreateTimeout: f.onCreateTimeout, window: f.window, wait: f.window,
		groupsAdvice: func() string { f.groupReads++; return "" }}
	return policy.planCreateVerdict(f.id, f.remoteDetail, f.failure, event, f.record)
}

func TestCreateVerdict(t *testing.T) {
	t.Parallel()
	completed := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	pending := createRecord{UID: "held", Execution: "create-1"}
	latest := clusterNow{found: true, uid: "held", state: k0rdent.ClusterStateFailed, execution: pending.Execution,
		status: k0rdent.OperationStatusFailed, completed: completed, reason: "INSUFFICIENT_CAPACITY"}
	failed := failedClusterWait{error: platformRefusal{"no hosts available"}, reason: latest.reason}
	stopped := stoppedWaiting{what: "the cluster", last: creatingState}
	beforeWindow := func(interrupted bool) error {
		return failedClusterWait{error: stoppedWaiting{what: "the cluster", interrupted: interrupted, failing: failed.error}}
	}
	for _, tc := range []struct {
		name                                             string
		report                                           func(*createVerdictFixture) createVerdict
		change                                           func(*createVerdictFixture)
		wantState, message                               string
		wantError, mark, resume, replace, clear, project bool
	}{
		{name: "kept failure", report: initialCreateReport, wantState: failedState, mark: true, message: "no hosts available"},
		{name: "default taint", report: initialCreateReport, change: func(f *createVerdictFixture) { f.keep = false }, wantState: failedState, wantError: true, message: "marks the cluster tainted"},
		{name: "adopted failure", report: initialCreateReport, change: func(f *createVerdictFixture) { f.created = false }, wantState: failedState, message: "The adopted cluster is failed"},
		{name: "cancelled failure", report: initialCreateReport, change: func(f *createVerdictFixture) { e := failed; e.reason = "CANCELLED"; f.err = e }, wantState: failedState, mark: true, message: "The next plan replaces the cluster while it's still `failed`"},
		{name: "identity unbound", report: initialCreateReport, change: func(f *createVerdictFixture) { f.uid = ""; f.err = &clusterIdentityError{} }, clear: true, wantError: true, message: "State records no cluster"},
		{name: "timeout kept", report: initialCreateReport, change: func(f *createVerdictFixture) { f.err = stopped }, wantState: creatingState, message: "records it untainted"},
		{name: "timeout under token", report: initialCreateReport, change: func(f *createVerdictFixture) { f.err, f.token, f.keep = stopped, true, false }, wantError: true, message: "To keep this current row, run `terraform untaint '<address>'` before applying."},
		{name: "interrupt under token", report: initialCreateReport, change: func(f *createVerdictFixture) {
			e := stopped
			e.interrupted = true
			f.err, f.token, f.keep = e, true, false
		}, wantState: creatingState, message: "run was interrupted"},
		{name: "interrupt by default", report: initialCreateReport, change: func(f *createVerdictFixture) {
			e := stopped
			e.interrupted = true
			f.err, f.keep = e, false
		}, wantState: creatingState, message: "The run was interrupted while the cluster was `creating`. State records it untainted"},
		// Without a verified UID nothing ties the row to this create, so the
		// interrupt still taints it.
		{name: "interrupt by default without a UID", report: initialCreateReport, change: func(f *createVerdictFixture) {
			e := stopped
			e.interrupted = true
			f.err, f.keep, f.uid = e, false, ""
		}, wantError: true, message: "Terraform marks it tainted"},
		{name: "readback gone", report: readbackCreateReport, change: func(f *createVerdictFixture) { f.found = false }, wantState: creatingState, message: "reading it answered 404"},
		{name: "readback failed", report: readbackCreateReport, change: func(f *createVerdictFixture) { f.readbackState = failedState; f.record = createRecord{} }, wantState: failedState, message: "The next normal apply can wait"},
		{name: "claim failed", report: initialCreateReport, change: func(f *createVerdictFixture) { f.token, f.keep, f.created = true, false, false }, wantState: failedState, message: "The adopted cluster is failed"},
		{name: "resume own failed execution", report: resumedCreateReport, mark: true, wantError: true, message: "the next plan replaces the cluster while it's still `failed`"},
		{name: "resume kept failure", report: resumedCreateReport, change: func(f *createVerdictFixture) { f.onFailed = types.StringValue(failedKept) }, mark: true, message: "`on_failed` is `keep`"},
		{name: "resume later execution", report: resumedCreateReport, change: func(f *createVerdictFixture) { f.latest.execution = "upgrade" }},
		{name: "resume later UID", report: resumedCreateReport, change: func(f *createVerdictFixture) { f.latest.uid = "other" }},
		{name: "resume missing completion", report: resumedCreateReport, change: func(f *createVerdictFixture) { f.latest.completed = time.Time{} }},
		{name: "resume cancelled operation", report: resumedCreateReport, change: func(f *createVerdictFixture) {
			f.latest.reason, f.latest.status = "CANCELLED", k0rdent.OperationStatusCancelled
		}, mark: true, wantError: true, message: "the next plan replaces the cluster while it's still `failed`"},
		{name: "resume saw active", report: resumedCreateReport, change: func(f *createVerdictFixture) { f.sawActive = true }},
		{name: "resume provisional timeout", report: resumedCreateReport, change: func(f *createVerdictFixture) { f.err = beforeWindow(false) }, wantError: true, message: "this run's create timeout ended first"},
		{name: "resume provisional interrupt", report: resumedCreateReport, change: func(f *createVerdictFixture) { f.err = beforeWindow(true) }, wantError: true, message: "this run was interrupted first"},
		{name: "resume deleted", report: resumedCreateReport, change: func(f *createVerdictFixture) { f.err = platformRefusal{"deleted"} }, wantError: true, message: "was deleted while its create was waited for"},
		{name: "plan pending failure", report: plannedCreateReport, change: func(f *createVerdictFixture) { f.state = failedState }, resume: true, message: "The create operation failed. The platform can still bring it back"},
		{name: "plan pending mismatch", report: plannedCreateReport, change: func(f *createVerdictFixture) { f.state = failedState; f.latest.execution = "upgrade" }, resume: true, message: "The provider couldn't confirm that the original create operation failed. The platform can still bring it back"},
		{name: "plan settled failure", report: plannedCreateReport, change: func(f *createVerdictFixture) { f.state, f.record.CompletedAt = failedState, completed }, replace: true, message: "A destroy-first replacement deletes UID held if deletion succeeds. Check the order before applying."},
		{name: "plan changed completion", report: plannedCreateReport, change: func(f *createVerdictFixture) {
			f.state, f.record.CompletedAt = failedState, completed.Add(-time.Second)
		}, resume: true, message: "The provider couldn't confirm that the original create operation failed."},
		{name: "plan kept failure", report: plannedCreateReport, change: func(f *createVerdictFixture) {
			f.state, f.record.CompletedAt, f.onFailed = failedState, completed, types.StringValue(failedKept)
		}, message: "`on_failed` is `keep`"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := createVerdictFixture{id: "c1", uid: "held", state: creatingState, keep: true, created: true,
				found: true, err: failed, record: pending, latest: latest, window: time.Minute}
			if tc.change != nil {
				tc.change(&f)
			}
			v := tc.report(&f)
			if v.state != tc.wantState || v.failedAt.IsZero() == tc.mark || v.resume != tc.resume || v.replace != tc.replace ||
				v.clear != tc.clear || v.project != tc.project || v.diagnostics.HasError() != tc.wantError {
				t.Errorf("verdict %+v, want state %q, failure %t, resume %t, replace %t, clear %t, project %t, error %t",
					v, tc.wantState, tc.mark, tc.resume, tc.replace, tc.clear, tc.project, tc.wantError)
			}
			if text := diagText(v.diagnostics); len(v.diagnostics) != 0 && tc.message == "" || !strings.Contains(text, tc.message) {
				t.Errorf("diagnostics %q, want %q", text, tc.message)
			} else if unknown := strings.Contains(text, "couldn't confirm that the original create"); (f.groupReads != 0) != unknown {
				t.Errorf("%d reads for the group advice, although the text is %q", f.groupReads, text)
			}
		})
	}
}

func TestAdvanceEvidenceEventMatrix(t *testing.T) {
	t.Parallel()
	completed := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	none := createRecord{TokenSent: true}
	held := createRecord{UID: "held", TokenSent: true, TagDigest: "digest"}
	pending := createRecord{UID: "held", Execution: "create-1", TokenSent: true, TagDigest: "digest"}
	proven := pending
	proven.CompletedAt = completed
	heldWithoutDigest := createRecord{UID: "held", TokenSent: true}
	pendingWithoutDigest := createRecord{UID: "held", Execution: "create-1", TokenSent: true}
	unchanged := [4]evidenceResult{
		{record: none, finding: createNoEvidence},
		{record: held, finding: createHeld},
		{record: pending, finding: createPending},
		{record: proven, finding: createProvenFailed},
	}
	creating := clusterNow{found: true, uid: "held", state: k0rdent.ClusterStateCreating, execution: "create-1", status: k0rdent.OperationStatusRunning}
	failedNow := clusterNow{found: true, uid: "held", state: k0rdent.ClusterStateFailed, execution: "create-1",
		status: k0rdent.OperationStatusFailed, completed: completed, reason: "RESERVATION_FAILED"}
	activeNow := clusterNow{found: true, uid: "held", state: k0rdent.ClusterStateActive, execution: "create-1", status: k0rdent.OperationStatusRunning}
	foreignNow := failedNow
	foreignNow.uid = "other"
	failed := failedClusterWait{error: platformRefusal{"no hosts available"}, reason: failedNow.reason}
	cancelled := failed
	cancelled.reason = string(k0rdent.StateReasonCANCELLED)
	cancelledNow := failedNow
	cancelledNow.reason = cancelled.reason
	cancelledOperation := cancelledNow
	cancelledOperation.status = k0rdent.OperationStatusCancelled
	provenCancelled := proven
	provenCancelled.Cancelled = true
	beforeWindow := stoppedCreateWait{err: failedClusterWait{error: stoppedWaiting{what: "the cluster", failing: failed.error}}, latest: failedNow}
	beforeWindowInterrupted := beforeWindow
	beforeWindowInterrupted.err = failedClusterWait{error: stoppedWaiting{what: "the cluster", interrupted: true, failing: failed.error}}
	for _, tc := range []struct {
		name  string
		event createEvent
		want  [4]evidenceResult
	}{
		{name: "accepted reply", event: acceptedCreateReply{now: creating}, want: [4]evidenceResult{
			{record: pendingWithoutDigest, finding: createPending},
			{record: pending, finding: createPending},
			{record: pending, finding: createPending},
			{record: proven, finding: createProvenFailed},
		}},
		{name: "accepted reply without UID", event: acceptedCreateReply{}, want: [4]evidenceResult{
			{record: none, finding: createIdentityUnconfirmed},
			{record: held, finding: createIdentityUnconfirmed},
			{record: pending, finding: createIdentityUnconfirmed},
			{record: proven, finding: createIdentityUnconfirmed},
		}},
		{name: "claimed reply", event: claimedCreateReply{uid: "held"}, want: [4]evidenceResult{
			{record: heldWithoutDigest, finding: createHeld}, unchanged[1], unchanged[2], unchanged[3],
		}},
		{name: "claimed foreign reply", event: claimedCreateReply{uid: "other"}, want: [4]evidenceResult{
			{record: createRecord{UID: "other", TokenSent: true}, finding: createHeld},
			{record: held, finding: createIdentityUnconfirmed},
			{record: pending, finding: createIdentityUnconfirmed},
			{record: proven, finding: createIdentityUnconfirmed},
		}},
		{name: "held creating poll", event: heldCreatePoll{now: creating, tokenMatched: true}, want: [4]evidenceResult{
			{record: pendingWithoutDigest, finding: createPending}, {record: pending, finding: createPending}, unchanged[2], unchanged[3],
		}},
		{name: "held failed poll", event: heldCreatePoll{now: failedNow, tokenMatched: true}, want: [4]evidenceResult{
			{record: heldWithoutDigest, finding: createHeld}, unchanged[1], unchanged[2], unchanged[3],
		}},
		{name: "held active poll", event: heldCreatePoll{now: activeNow, tokenMatched: true}, want: [4]evidenceResult{
			{record: heldWithoutDigest, finding: createActive},
			{record: held, finding: createActive},
			{record: pending, finding: createActive},
			{record: held, finding: createActive},
		}},
		{name: "held foreign poll", event: heldCreatePoll{now: foreignNow, tokenMatched: true}, want: [4]evidenceResult{
			{record: createRecord{UID: "other", TokenSent: true}, finding: createHeld},
			{record: held, finding: createIdentityUnconfirmed},
			{record: pending, finding: createIdentityUnconfirmed},
			{record: proven, finding: createIdentityUnconfirmed},
		}},
		{name: "wait timeout", event: stoppedCreateWait{err: stoppedWaiting{what: "the cluster"}, latest: creating}, want: unchanged},
		{name: "wait interrupt", event: stoppedCreateWait{err: stoppedWaiting{what: "the cluster", interrupted: true}, latest: creating}, want: unchanged},
		{name: "wait terminal failure", event: stoppedCreateWait{err: failed, latest: failedNow}, want: [4]evidenceResult{
			unchanged[0], unchanged[1], {record: proven, finding: createProvenFailed}, unchanged[3],
		}},
		{name: "wait cancelled failure", event: stoppedCreateWait{err: cancelled, latest: cancelledNow}, want: [4]evidenceResult{
			unchanged[0], unchanged[1], {record: proven, finding: createProvenFailed}, unchanged[3],
		}},
		{name: "wait cancelled operation", event: stoppedCreateWait{err: cancelled, latest: cancelledOperation}, want: [4]evidenceResult{
			unchanged[0], unchanged[1], {record: provenCancelled, finding: createProvenFailed}, unchanged[3],
		}},
		{name: "wait foreign failure", event: stoppedCreateWait{err: failed, latest: foreignNow}, want: unchanged},
		{name: "wait stopped before window", event: beforeWindow, want: [4]evidenceResult{
			unchanged[0], unchanged[1], {record: pending, finding: createFailureWindowOpen}, unchanged[3],
		}},
		{name: "interrupt stopped before window", event: beforeWindowInterrupted, want: [4]evidenceResult{
			unchanged[0], unchanged[1], {record: pending, finding: createFailureWindowOpen}, unchanged[3],
		}},
		{name: "wait read error", event: stoppedCreateWait{err: errors.New("read failed"), latest: failedNow}, want: unchanged},
		{name: "wait platform refusal", event: stoppedCreateWait{err: platformRefusal{"deleted"}}, want: [4]evidenceResult{
			{record: none, finding: createIdentityUnconfirmed},
			{record: held, finding: createIdentityUnconfirmed},
			{record: pending, finding: createIdentityUnconfirmed},
			{record: proven, finding: createIdentityUnconfirmed},
		}},
		{name: "confirmed failed readback", event: confirmedCreateReadback{now: failedNow, tokenMatched: true}, want: [4]evidenceResult{
			{record: heldWithoutDigest, finding: createHeld}, unchanged[1], unchanged[2], unchanged[3],
		}},
		{name: "confirmed active readback", event: confirmedCreateReadback{now: activeNow, tokenMatched: true}, want: [4]evidenceResult{
			{record: heldWithoutDigest, finding: createActive},
			{record: held, finding: createActive},
			{record: pending, finding: createActive},
			{record: held, finding: createActive},
		}},
		{name: "readback without UID", event: confirmedCreateReadback{now: clusterNow{found: true}, tokenMatched: true}, want: [4]evidenceResult{
			{record: none, finding: createIdentityUnconfirmed},
			{record: held, finding: createIdentityUnconfirmed},
			{record: pending, finding: createIdentityUnconfirmed},
			{record: proven, finding: createIdentityUnconfirmed},
		}},
	} {
		for i, prior := range []struct {
			name   string
			record createRecord
		}{{"no evidence", none}, {"held UID", held}, {"pending execution", pending}, {"proven failure", proven}} {
			t.Run(tc.name+"/"+prior.name, func(t *testing.T) {
				got := advance(createEvidence(prior.record), tc.event)
				if got.record != tc.want[i].record {
					t.Errorf("record = %+v, want %+v", got.record, tc.want[i].record)
				}
				if got.finding != tc.want[i].finding {
					t.Errorf("finding = %v, want %v", got.finding, tc.want[i].finding)
				}
			})
		}
	}
}

func TestCreateExecutionComesOnlyFromTheRunningCreate(t *testing.T) {
	t.Parallel()
	uid := uuid.MustParse("00000000-0000-4000-8000-000000000001")
	creating, failed := k0rdent.ClusterStateCreating, k0rdent.ClusterStateFailed
	running, unsuccessful := k0rdent.OperationStatusRunning, k0rdent.OperationStatusFailed
	original, later := "original", "later"
	var observed clusterCreateObservation
	observed.see(k0rdent.Cluster{Uid: &uid, State: &creating,
		Operation: &k0rdent.Operation{ExecutionId: &original, Status: &running}})
	if observed.firstExecution != original {
		t.Fatalf("create execution = %q, want %q", observed.firstExecution, original)
	}
	observed.see(k0rdent.Cluster{Uid: &uid, State: &failed,
		Operation: &k0rdent.Operation{ExecutionId: &later, Status: &unsuccessful}})
	if observed.firstExecution != original {
		t.Fatalf("a failed later operation replaced the execution with %q", observed.firstExecution)
	}
	var unproven clusterCreateObservation
	unproven.see(k0rdent.Cluster{Uid: &uid, State: &failed,
		Operation: &k0rdent.Operation{ExecutionId: &later, Status: &unsuccessful}})
	if unproven.firstExecution != "" {
		t.Fatalf("a failed response supplied create execution %q", unproven.firstExecution)
	}
}

func protocolCreateRecord(t *testing.T, raw []byte) createRecord {
	t.Helper()
	var private map[string][]byte
	if err := json.Unmarshal(raw, &private); err != nil {
		t.Fatal(err)
	}
	var record createRecord
	if raw := private[createRecordKey.name]; len(raw) != 0 {
		if err := json.Unmarshal(raw, &record); err != nil {
			t.Fatal(err)
		}
	}
	return record
}

func TestCreateRecord(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	private := memPrivate{}
	record := createRecord{UID: "held", Execution: "original", CompletedAt: time.Unix(1, 0).UTC(), TokenSent: true}
	record.observeTag("held", "durable-token")
	if ds := record.save(ctx, private); ds.HasError() {
		t.Fatal(ds)
	}
	for _, tc := range []struct {
		held string
		want createRecord
	}{
		{"held", record},
		{"another", createRecord{UID: "another"}},
		{"", createRecord{}},
	} {
		if got := loadCreateRecord(ctx, private, tc.held); got != tc.want {
			t.Errorf("UID %q: record = %+v, want %+v", tc.held, got, tc.want)
		}
	}
	raw, _ := private.GetKey(ctx, createRecordKey.name)
	if len(private) != 1 || strings.Contains(string(raw), "durable-token") || record.TagDigest != tokenDigest("durable-token") {
		t.Errorf("private record didn't store only the digest: %s", raw)
	}
	record.forgetFailure()
	if record.failed() || record.pending() || !record.TokenSent || record.TagDigest == "" {
		t.Errorf("clearing the failure left %+v", record)
	}
}

// A 201 without a UID is a lost answer, so the cluster read back under the id
// has to prove it's this create's. With a configured create token, a read that
// names another UID without the token records no row, so the next
// same-configuration plan finds the create by its token.
func TestAFirstPollWithoutTheDerivedCreateTokenRecordsNoUID(t *testing.T) {
	t.Parallel()
	const other = "00000000-0000-4000-8000-000000000123"
	platform := hardwarePlatform(t, "cluster")
	polled := false
	platform.answer = func(r *http.Request, body map[string]any) {
		if r.Method == http.MethodPost {
			delete(body, "uid")
			return
		}
		polled = true
		body["uid"], body["state"], body["tags"] = other, "active", map[string]any{}
	}
	run := hardwareRun(t, "cluster", platform, map[string]tftypes.Value{
		onCreateTimeoutAttribute: tftypes.NewValue(tftypes.String, createTimeoutKeeps),
	}, map[string]string{"create": "5s", "update": "5s"})
	null := tftypes.NewValue(run.obj, nil)
	got := run.apply(context.Background(), null, run.plan(null, nil))
	text := strings.Join(diagnosticErrors(got.diags), "\n")
	if !polled || !strings.Contains(text, `A cluster named "c1" already exists`) || !got.state.IsNull() {
		t.Errorf("polled %t, recorded a row %t, errors:\n%s", polled, !got.state.IsNull(), text)
	}
}

// A kept create whose reply omitted the UID uses the UID its wait learned
// when a poll or the final readback fails. The warning keeps the last
// observed lifecycle state and leaves the row untainted.
func TestAKeptCreateUsesTheUIDItsWaitLearnedWhenReadbackFails(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		status    int
		goodReads int32
	}{
		{http.StatusForbidden, 1},
		{http.StatusNotFound, 1},
		{http.StatusInternalServerError, 2}, // A 5xx during polling is retried. Fail the final readback.
	} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			t.Parallel()
			platform := keptCreateReadbackFailurePlatform(t, tc.status, tc.goodReads)
			run := hardwareRun(t, "cluster", platform, map[string]tftypes.Value{
				onCreateTimeoutAttribute: str(createTimeoutKeeps),
			}, map[string]string{"create": "5s", "update": "5s"})
			null := tftypes.NewValue(run.obj, nil)
			got := run.apply(context.Background(), null, run.plan(null, nil))
			assertKeptCreateReadbackResult(t, platform, got, 3+int(tc.goodReads))
		})
	}
}

func keptCreateReadbackFailurePlatform(t *testing.T, status int, goodReads int32) *slowPlatform {
	t.Helper()
	platform := hardwarePlatform(t, "cluster")
	platform.createState = "updating"
	var reads atomic.Int32
	platform.answer = func(r *http.Request, body map[string]any) {
		if r.Method == http.MethodPost {
			delete(body, "uid")
			return
		}
		if !strings.HasSuffix(r.URL.Path, "/c1") || body["state"] == "" || reads.Add(1) != goodReads {
			return
		}
		delete(body, "state")
		platform.refuseRead(status)
	}
	return platform
}

func assertKeptCreateReadbackResult(t *testing.T, platform *slowPlatform, got applied, wantReads int) {
	t.Helper()
	if errs := diagnosticErrors(got.diags); len(errs) != 0 {
		t.Errorf("readback returned errors, want one warning and an untainted row: %v", errs)
	}
	if text := protoDiagText(got.diags); !strings.Contains(text, "WARNING: Could not confirm the cluster after create") {
		t.Errorf("diagnostics don't contain the readback warning:\n%s", text)
	}
	uid, ok := platform.body["uid"].(string)
	if !ok {
		t.Fatal("the platform fixture has no UID")
	}
	if got.state.IsNull() {
		t.Fatal("create left a null row, want the polled UID untainted")
	}
	var values map[string]tftypes.Value
	if err := got.state.As(&values); err != nil {
		t.Fatal(err)
	}
	var stateUID string
	if err := values["uid"].As(&stateUID); err != nil || stateUID != uid {
		t.Errorf("state UID = %q, %v, want %q", stateUID, err, uid)
	}
	if state := protoStateOf(t, got.state); state != "updating" {
		t.Errorf("lifecycle state = %q, want the last observed updating state", state)
	}
	if reads := platform.sent(http.MethodGet, "/c1"); reads != wantReads {
		t.Errorf("cluster reads = %d, want %d including the failed read", reads, wantReads)
	}
}

// A kept create whose 201 named no execution saves the one a `creating`
// poll under the running operation learns, so a later failure of that
// execution can be classified.
func TestAKeptCreateSavesTheExecutionItsPollLearned(t *testing.T) {
	t.Parallel()
	platform := hardwarePlatform(t, "cluster")
	platform.answer = func(r *http.Request, body map[string]any) {
		body["operation"] = map[string]any{"executionId": "original", "status": "running"}
		if r.Method == http.MethodPost {
			body["operation"] = map[string]any{"status": "running"}
		}
	}
	run := hardwareRun(t, "cluster", platform, map[string]tftypes.Value{
		onCreateTimeoutAttribute: tftypes.NewValue(tftypes.String, createTimeoutKeeps),
	}, map[string]string{"create": "1s", "update": "1s"})
	null := tftypes.NewValue(run.obj, nil)
	got := run.apply(context.Background(), null, run.plan(null, nil))
	uid, ok := platform.body["uid"].(string)
	if !ok {
		t.Fatal("the platform fixture has no UID")
	}
	// The kept create also records the digest of the token tag it read, as a
	// refresh would, but no durable token mark.
	tags, ok := platform.body["tags"].(map[string]any)
	token := createTokenOfFreeform(&tags)
	if !ok || token == "" {
		t.Fatal("the platform fixture has no create token")
	}
	pending := protocolCreateRecord(t, got.private)
	if want := (createRecord{UID: uid, Execution: "original", TagDigest: tokenDigest(token)}); pending != want {
		t.Errorf("pending create = %+v, want %+v: the polled execution without a durable token mark", pending, want)
	}
}

// Under a create token, a first read without a UID isn't proof either, so a
// readback can't then name another cluster's UID without the token. The 201
// named no UID, so that first read is the lost answer's lookup.
func TestAFirstPollWithoutAUIDIsNoReadiness(t *testing.T) {
	t.Parallel()
	const other = "00000000-0000-4000-8000-000000000123"
	platform := hardwarePlatform(t, "cluster")
	gets := 0
	platform.answer = func(r *http.Request, body map[string]any) {
		if r.Method == http.MethodPost {
			delete(body, "uid")
			return
		}
		if !strings.HasSuffix(r.URL.Path, "/c1") || body["state"] == "" {
			return
		}
		if gets++; gets == 1 {
			delete(body, "uid")
			body["state"] = "active"
			return
		}
		body["uid"], body["state"], body["tags"] = other, "active", map[string]any{}
	}
	run := hardwareRun(t, "cluster", platform, map[string]tftypes.Value{
		createTokenAttribute:     tftypes.NewValue(tftypes.String, "durable-token"),
		onCreateTimeoutAttribute: tftypes.NewValue(tftypes.String, createTimeoutKeeps),
	}, map[string]string{"create": "5s", "update": "5s"})
	null := tftypes.NewValue(run.obj, nil)
	got := run.apply(context.Background(), null, run.plan(null, nil))
	text := strings.Join(diagnosticErrors(got.diags), "\n")
	if !strings.Contains(text, "lookup returned no UID") ||
		!strings.Contains(text, "Reading it back found an object without a platform UID") || !got.state.IsNull() {
		t.Errorf("recorded a row %t, errors:\n%s", !got.state.IsNull(), text)
	}
}

func TestFailedCreateReplacementNamesHeldUID(t *testing.T) {
	t.Parallel()
	completed := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, sent := range []bool{false, true} {
		record := createRecord{UID: "held", Execution: "create-1", CompletedAt: completed, TokenSent: sent}
		now := clusterNow{found: true, uid: record.UID, state: k0rdent.ClusterStateFailed,
			execution: record.Execution, status: k0rdent.OperationStatusFailed, completed: completed}
		v := plannedCreateReport(&createVerdictFixture{id: "c1", record: record, latest: now,
			onCreateTimeout: types.StringValue(createTimeoutKeeps), remoteDetail: " RESERVATION_FAILED"})
		if !v.replace {
			t.Errorf("token sent %t, missing replacement", sent)
		}
		containsAll(t, "replacement warning", diagText(v.diagnostics), "after its create failed", "A destroy-first replacement deletes UID "+record.UID+" if deletion succeeds.", "A create-before-destroy attempt can claim or refuse the cluster first.", "RESERVATION_FAILED")
	}
}

func (o *clusterCreateObservation) see(c k0rdent.Cluster) {
	o.seeObservation(cluster.FromWire(c))
}
