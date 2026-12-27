package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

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
		stage                                            createStage
		change                                           func(*createFacts)
		wantState, message                               string
		wantError, mark, resume, replace, clear, project bool
	}{
		{name: "kept failure", stage: createWait, wantState: failedState, mark: true, message: "no hosts available"},
		{name: "default taint", stage: createWait, change: func(f *createFacts) { f.keep = false }, wantState: failedState, wantError: true, message: "marks the cluster tainted"},
		{name: "adopted failure", stage: createWait, change: func(f *createFacts) { f.created = false }, wantState: failedState, message: "The adopted cluster is failed"},
		{name: "cancelled failure", stage: createWait, change: func(f *createFacts) { e := failed; e.reason = "CANCELLED"; f.err = e }, wantState: failedState, message: "keeps it as cancelled"},
		{name: "identity unbound", stage: createWait, change: func(f *createFacts) { f.uid = ""; f.err = &clusterIdentityError{} }, clear: true, wantError: true, message: "State records no cluster"},
		{name: "timeout kept", stage: createWait, change: func(f *createFacts) { f.err = stopped }, wantState: creatingState, message: "records it untainted"},
		{name: "timeout under token", stage: createWait, change: func(f *createFacts) { f.err, f.token, f.keep = stopped, true, false }, wantError: true, message: "next apply replaces it"},
		{name: "interrupt under token", stage: createWait, change: func(f *createFacts) { e := stopped; e.interrupted = true; f.err, f.token, f.keep = e, true, false }, wantState: creatingState, message: "run was interrupted"},
		{name: "readback gone", stage: createReadback, change: func(f *createFacts) { f.found = false }, wantState: creatingState, message: "reading it answered 404"},
		{name: "readback failed", stage: createReadback, change: func(f *createFacts) { f.readbackState = failedState; f.record = createRecord{} }, wantState: failedState, message: "The next normal apply can wait"},
		{name: "readback adopt", stage: createReadback, change: func(f *createFacts) { f.readbackState, f.adopt = failedState, true }, project: true},
		{name: "claim failed", stage: createClaim, change: func(f *createFacts) { f.state, f.token, f.keep, f.created = failedState, true, false, false }, wantError: true, message: "matching the create token is already failed"},
		{name: "resume own failed execution", stage: createResumeWait, mark: true, message: "next same-configuration plan replaces"},
		{name: "resume later execution", stage: createResumeWait, change: func(f *createFacts) { f.latest.execution = "upgrade" }},
		{name: "resume later UID", stage: createResumeWait, change: func(f *createFacts) { f.latest.uid = "other" }},
		{name: "resume missing completion", stage: createResumeWait, change: func(f *createFacts) { f.latest.completed = time.Time{} }},
		{name: "resume cancelled operation", stage: createResumeWait, change: func(f *createFacts) { f.latest.reason = "CANCELLED" }},
		{name: "resume saw active", stage: createResumeWait, change: func(f *createFacts) { f.sawActive = true }},
		{name: "resume provisional timeout", stage: createResumeWait, change: func(f *createFacts) { f.err = beforeWindow(false) }, wantError: true, message: "this run's create timeout ended first"},
		{name: "resume provisional interrupt", stage: createResumeWait, change: func(f *createFacts) { f.err = beforeWindow(true) }, wantError: true, message: "this run was interrupted first"},
		{name: "resume deleted", stage: createResumeWait, change: func(f *createFacts) { f.err = platformRefusal{"deleted"} }, wantError: true, message: "was deleted while its create was waited for"},
		{name: "plan pending failure", stage: createPlan, change: func(f *createFacts) { f.state = failedState }, resume: true, message: "after its operation completed"},
		{name: "plan pending mismatch", stage: createPlan, change: func(f *createFacts) { f.state = failedState; f.latest.execution = "upgrade" }, resume: true, message: "Its last change didn't finish"},
		{name: "plan settled failure", stage: createPlan, change: func(f *createFacts) { f.state, f.record.CompletedAt = failedState, completed }, replace: true, message: "plan replaces cluster"},
		{name: "plan changed completion", stage: createPlan, change: func(f *createFacts) { f.state, f.record.CompletedAt = failedState, completed.Add(-time.Second) }, resume: true, message: "Its last change didn't finish"},
		{name: "plan kept failure", stage: createPlan, change: func(f *createFacts) {
			f.state, f.record.CompletedAt, f.onFailed = failedState, completed, types.StringValue(failedKept)
		}, message: "`on_failed` is `keep`"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := createFacts{stage: tc.stage, id: "c1", uid: "held", state: creatingState, keep: true, created: true,
				found: true, err: failed, record: pending, latest: latest, window: time.Minute}
			if tc.change != nil {
				tc.change(&f)
			}
			v := decideCreate(f)
			if v.state != tc.wantState || v.failedAt.IsZero() == tc.mark || v.resume != tc.resume || v.replace != tc.replace ||
				v.clear != tc.clear || v.project != tc.project || v.diagnostics.HasError() != tc.wantError {
				t.Errorf("verdict %+v, want state %q, failure %t, resume %t, replace %t, clear %t, project %t, error %t",
					v, tc.wantState, tc.mark, tc.resume, tc.replace, tc.clear, tc.project, tc.wantError)
			}
			if text := diagText(v.diagnostics); len(v.diagnostics) != 0 && tc.message == "" || !strings.Contains(text, tc.message) {
				t.Errorf("diagnostics %q, want %q", text, tc.message)
			}
		})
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

// A 201 without a UID leaves the first poll to name the cluster. Under a
// create token, a poll that names another UID without the token records no
// row, so the next same-configuration plan finds the create by its token.
func TestAFirstPollWithoutTheCreateTokenRecordsNoUID(t *testing.T) {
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
		createTokenAttribute:     tftypes.NewValue(tftypes.String, "durable-token"),
		onCreateTimeoutAttribute: tftypes.NewValue(tftypes.String, createTimeoutKeeps),
	}, map[string]string{"create": "5s"})
	null := tftypes.NewValue(run.obj, nil)
	got := run.apply(context.Background(), null, run.plan(null, nil))
	text := strings.Join(diagnosticErrors(got.diags), "\n")
	if !polled || !strings.Contains(text, "Could not confirm the cluster's identity") || !got.state.IsNull() {
		t.Errorf("polled %t, recorded a row %t, errors:\n%s", polled, !got.state.IsNull(), text)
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
	}, map[string]string{"create": "1s"})
	null := tftypes.NewValue(run.obj, nil)
	got := run.apply(context.Background(), null, run.plan(null, nil))
	uid, ok := platform.body["uid"].(string)
	if !ok {
		t.Fatal("the platform fixture has no UID")
	}
	pending := protocolCreateRecord(t, got.private)
	if pending != (createRecord{UID: uid, Execution: "original"}) {
		t.Errorf("pending create = %+v, want the polled execution", pending)
	}
}

// Under a create token, a first poll without a UID isn't readiness either, so
// a readback can't then name another cluster's UID without the token.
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
	}, map[string]string{"create": "5s"})
	null := tftypes.NewValue(run.obj, nil)
	got := run.apply(context.Background(), null, run.plan(null, nil))
	text := strings.Join(diagnosticErrors(got.diags), "\n")
	if !strings.Contains(text, "poll returned no UID") || !got.state.IsNull() {
		t.Errorf("recorded a row %t, errors:\n%s", !got.state.IsNull(), text)
	}
}
