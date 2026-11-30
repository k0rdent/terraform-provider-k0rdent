package provider

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func TestFailedClusterCreateWarnsOnlyWithKeep(t *testing.T) {
	window := ProvisionalFailureWindow
	ProvisionalFailureWindow = 10 * time.Millisecond
	t.Cleanup(func() { ProvisionalFailureWindow = window })
	for _, mode := range []string{"", "taint", "keep"} {
		for _, token := range []string{"", "durable-token"} {
			t.Run(mode+"/"+token, func(t *testing.T) {
				platform := hardwarePlatform(t, "cluster")
				platform.createState = "failed"
				platform.body["operation"] = map[string]any{"executionId": "original", "status": "failed", "completedAt": "2026-01-01T00:00:00Z"}
				platform.body["stateReason"] = "INSUFFICIENT_CAPACITY"
				platform.body["stateMessage"] = "no hosts available"
				set := map[string]tftypes.Value{}
				if mode != "" {
					set[onCreateTimeoutAttribute] = tftypes.NewValue(tftypes.String, mode)
				}
				if token != "" {
					set[createTokenAttribute] = tftypes.NewValue(tftypes.String, token)
				}
				run := hardwareRun(t, "cluster", platform, set, map[string]string{"create": "5s"})
				null := tftypes.NewValue(run.obj, nil)
				first := run.apply(context.Background(), null, run.plan(null, nil))
				errs := diagnosticErrors(first.diags)
				if (len(errs) == 0) != (mode == "keep") {
					t.Errorf("failed create errors = %v, want a warning only with keep", errs)
				}
				if got := stateOf(t, first.state); got != "failed" {
					t.Errorf("recorded state = %q, want failed", got)
				}
				var state map[string]tftypes.Value
				var uid string
				if err := first.state.As(&state); err != nil {
					t.Fatal(err)
				}
				if err := state["uid"].As(&uid); err != nil || uid == "" || uid != platform.body["uid"] {
					t.Errorf("recorded UID = %q (%v), platform UID = %v", uid, err, platform.body["uid"])
				}
				var text string
				for _, d := range first.diags {
					text += d.Summary + ": " + d.Detail + "\n"
				}
				containsAll(t, "failed create", text, "INSUFFICIENT_CAPACITY", "no hosts available", "replace")
				if strings.Contains(text, "terraform untaint") || strings.Contains(text, "terraform import") {
					t.Errorf("failed create advises manual recovery:\n%s", text)
				}
				if n := platform.sent(http.MethodDelete, ""); n != 0 {
					t.Errorf("create sent %d deletes, want none", n)
				}
				refreshed, private := run.read(first.state, first.private)
				planned := run.plan(refreshed, private)
				if (len(planned.replace) != 0) != (mode == "keep") {
					t.Errorf("plan replacements = %v, want a private mark only with keep", planned.replace)
				}
				if mode == "keep" {
					checkKeptCreatePlans(t, run, platform, refreshed, private, token != "")
					platform.settle()
					if got := run.plan(refreshed, private); len(got.replace) != 0 {
						t.Error("a plan without refresh replaced a platform cluster that recovered")
					}
					platform.set("failed")
					platform.body["stateReason"] = "CANCELLED"
					cancelled, cancelledPrivate := run.read(refreshed, private)
					if got := run.plan(cancelled, cancelledPrivate); len(got.replace) != 0 {
						t.Error("a cancelled cluster's plan replaced it")
					}
					platform.body["stateReason"] = "INSUFFICIENT_CAPACITY"
					oldUID := platform.body["uid"]
					platform.body["uid"] = "00000000-0000-4000-8000-00000000000b"
					if got := run.plan(refreshed, private); len(got.replace) != 0 {
						t.Error("the plan replaced a cluster with a different UID")
					}
					platform.body["uid"] = oldUID
				}
				platform.settle()
				active, private := run.read(refreshed, private)
				if got := stateOf(t, active); got != "active" {
					t.Fatalf("recovered state = %q, want active", got)
				}
				if got := run.plan(active, private); len(got.replace) != 0 || !got.state.Equal(active) {
					t.Error("the recovered cluster didn't plan an empty change")
				}
				platform.set("failed")
				later, private := run.read(active, private)
				if got := run.plan(later, private); len(got.replace) != 0 || stateOf(t, got.state) != "(known after apply)" {
					t.Error("a failure after recovery should plan a wait without replacing the cluster")
				}
			})
		}
	}
	t.Run("durable token recovery doesn't prove the create failed", func(t *testing.T) {
		platform := hardwarePlatform(t, "cluster")
		platform.conflictOnCreate = true
		platform.settle()
		platform.set("failed")
		platform.body["tags"] = map[string]any{createTokenTag(): "durable-token"}
		run := hardwareRun(t, "cluster", platform, map[string]tftypes.Value{
			createTokenAttribute:     tftypes.NewValue(tftypes.String, "durable-token"),
			onCreateTimeoutAttribute: tftypes.NewValue(tftypes.String, "keep"),
		}, map[string]string{"create": "5s"})
		null := tftypes.NewValue(run.obj, nil)
		adopted := run.apply(context.Background(), null, run.plan(null, nil))
		if errs := diagnosticErrors(adopted.diags); len(errs) != 0 || stateOf(t, adopted.state) != "failed" {
			t.Fatalf("adopting failed cluster didn't record state without error: %v", errs)
		}
		refreshed, private := run.read(adopted.state, adopted.private)
		if got := run.plan(refreshed, private); len(got.replace) != 0 || stateOf(t, got.state) != "(known after apply)" {
			t.Error("the next plan should wait for the adopted cluster without replacing it")
		}
	})
	t.Run("a cancelled create doesn't set a failed create mark", func(t *testing.T) {
		platform := hardwarePlatform(t, "cluster")
		platform.createState = "failed"
		platform.body["stateReason"] = "CANCELLED"
		platform.body["operation"] = map[string]any{"executionId": "original", "status": "cancelled"}
		run := hardwareRun(t, "cluster", platform, map[string]tftypes.Value{
			onCreateTimeoutAttribute: tftypes.NewValue(tftypes.String, "keep"),
		}, map[string]string{"create": "5s"})
		null := tftypes.NewValue(run.obj, nil)
		cancelled := run.apply(context.Background(), null, run.plan(null, nil))
		if errs := diagnosticErrors(cancelled.diags); len(errs) != 0 || stateOf(t, cancelled.state) != "failed" {
			t.Fatalf("the cancelled create didn't record failed state without an error: %v", errs)
		}
		var marks map[string]json.RawMessage
		if err := json.Unmarshal(cancelled.private, &marks); err != nil {
			t.Fatal(err)
		}
		if _, marked := marks[failedCreateKey]; marked {
			t.Error("the cancelled create set the failed-create mark")
		}
	})
	t.Run("a successful replacement carries no failed create mark", func(t *testing.T) {
		platform := hardwarePlatform(t, "cluster")
		platform.createState = "failed"
		platform.body["operation"] = map[string]any{"executionId": "original", "status": "failed", "completedAt": "2026-01-01T00:00:00Z"}
		run := hardwareRun(t, "cluster", platform, map[string]tftypes.Value{
			onCreateTimeoutAttribute: tftypes.NewValue(tftypes.String, "keep"),
		}, map[string]string{"create": "5s"})
		null := tftypes.NewValue(run.obj, nil)
		first := run.apply(context.Background(), null, run.plan(null, nil))
		refreshed, private := run.read(first.state, first.private)
		replace := run.plan(refreshed, private)
		if len(replace.replace) != 1 {
			t.Fatal("failed cluster didn't plan replacement")
		}
		var prior map[string][]byte
		if err := json.Unmarshal(replace.private, &prior); err != nil || len(prior[failedCreateKey]) == 0 {
			t.Fatalf("the replacement lost the prior failed-create mark: %v", err)
		}
		prior[failedCreateKey] = []byte(`{"uid":"00000000-0000-4000-8000-00000000000b","execution":"original","completedAt":"2026-01-01T00:00:00Z"}`)
		wrongMarker, err := json.Marshal(prior)
		if err != nil {
			t.Fatal(err)
		}
		if got := run.plan(refreshed, wrongMarker); len(got.replace) != 0 {
			t.Error("a mark for the wrong UID allowed replacement")
		}
		platform.reap()
		platform.body["uid"] = "00000000-0000-4000-8000-00000000000b"
		platform.createState = "active"
		create := run.plan(null, replace.private)
		second := run.apply(context.Background(), null, create)
		if errs := diagnosticErrors(second.diags); len(errs) != 0 || stateOf(t, second.state) != "active" {
			t.Fatalf("the replacement didn't complete: %v", errs)
		}
		var marks map[string]json.RawMessage
		if err := json.Unmarshal(second.private, &marks); err != nil {
			t.Fatal(err)
		}
		if _, stale := marks[failedCreateKey]; stale {
			t.Error("the replacement inherited the failed-create mark")
		}
		platform.set("failed")
		later, private := run.read(second.state, second.private)
		if got := run.plan(later, private); len(got.replace) != 0 || stateOf(t, got.state) != "(known after apply)" {
			t.Error("a failure after successful replacement should plan a wait without another replacement")
		}
	})
}

func TestPendingCreateFailureRecordsItsMark(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	pending := pendingCreate{UID: "held", Execution: "original"}
	observed := &clusterCreateObservation{latest: clusterNow{found: true, uid: pending.UID, state: k0rdent.ClusterStateFailed,
		execution: pending.Execution, status: k0rdent.OperationStatusFailed, completed: now, reason: "RESERVATION_FAILED"}}
	private := memPrivate{}
	var diags diag.Diagnostics
	err := failedClusterWait{error: errors.New("create failed"), uid: pending.UID, reason: "RESERVATION_FAILED"}
	if !reportPendingCreateFailure(context.Background(), pending, observed, private, err, time.Minute, &diags) {
		t.Fatal("the pending create's own failed execution wasn't classified")
	}
	if got := failedCreate(context.Background(), private); got.UID != pending.UID || got.Execution != pending.Execution || !got.CompletedAt.Equal(now) {
		t.Fatalf("mark = %+v, want the pending create operation", got)
	}
	if !pendingCreateOf(context.Background(), private).missing() {
		t.Fatal("pending provenance wasn't cleared after classification")
	}
	if len(diags.Warnings()) != 1 || diags.HasError() {
		t.Fatalf("diagnostics = %v, want one untainted warning", diags)
	}
}

func TestUnconfirmedResumeUsesPrivateUIDAndOnePredicate(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	private := memPrivate{}
	if ds := recordUID(ctx, private, "held"); ds.HasError() {
		t.Fatal(ds)
	}
	state := clusterModel{OnCreateTimeout: types.StringValue(createTimeoutKeeps), State: types.StringNull(), UID: types.StringNull()}
	if !unconfirmedClusterCreate(ctx, state, private) {
		t.Fatal("a null public UID disabled the unconfirmed resume predicate")
	}
	state.State = types.StringValue(creatingState)
	if !unconfirmedClusterCreate(ctx, state, private) {
		t.Fatal("a creating kept row didn't need confirmation")
	}
	state.State = types.StringValue("active")
	if unconfirmedClusterCreate(ctx, state, private) {
		t.Fatal("an active cluster still needed create confirmation")
	}
	state.State = types.StringNull()
	state.OnCreateTimeout = types.StringNull()
	if unconfirmedClusterCreate(ctx, state, private) {
		t.Fatal("a row without keep used the unconfirmed resume predicate")
	}
	if got := heldClusterReadError(context.Background(), "", "held", "poll"); got == nil || !strings.Contains(got.Error(), "poll returned no UID") {
		t.Fatalf("poll diagnostic = %v", got)
	}
	if got := heldClusterReadError(context.Background(), "another", "held", "readback"); got == nil || !strings.Contains(got.Error(), "readback returned UID") {
		t.Fatalf("readback diagnostic = %v", got)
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

func TestFailedCreateMarkMustBelongToHeldUID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	private := memPrivate{}
	mark := failedCreateMark{UID: "held", Execution: "original", CompletedAt: time.Unix(1, 0).UTC()}
	if ds := recordFailedCreate(ctx, private, mark); ds.HasError() {
		t.Fatal(ds)
	}
	if ds := recordUID(ctx, private, "held"); ds.HasError() {
		t.Fatal(ds)
	}
	if got := heldFailedCreate(ctx, private); got != mark {
		t.Fatalf("matching mark = %+v, want %+v", got, mark)
	}
	if ds := recordUID(ctx, private, "another"); ds.HasError() {
		t.Fatal(ds)
	}
	if got := heldFailedCreate(ctx, private); !got.missing() {
		t.Fatalf("the row held another UID but accepted mark %+v", got)
	}
}

func checkKeptCreatePlans(t *testing.T, run *protocolRun, platform *slowPlatform, refreshed tftypes.Value, private []byte, token bool) {
	t.Helper()
	original := run.config
	defer func() { run.config = original }()
	var attrs map[string]tftypes.Value
	if err := original.As(&attrs); err != nil {
		t.Fatal(err)
	}
	kept := maps.Clone(attrs)
	kept[onFailedAttribute] = tftypes.NewValue(tftypes.String, "keep")
	run.config = tftypes.NewValue(run.obj, kept)
	if got := run.plan(refreshed, private); len(got.replace) != 0 {
		t.Error("on_failed keep didn't suppress failed-create replacement")
	}
	if !token {
		return
	}
	adopt := maps.Clone(attrs)
	adopt[adoptOnlyAttribute] = tftypes.NewValue(tftypes.Bool, true)
	run.config = tftypes.NewValue(run.obj, adopt)
	planned := run.plan(refreshed, private)
	if len(planned.replace) != 0 || stateOf(t, planned.state) != "failed" {
		t.Fatal("adopt-only didn't keep the failed cluster as it is")
	}
	got := run.apply(context.Background(), refreshed, planned)
	if errs := diagnosticErrors(got.diags); len(errs) != 0 || stateOf(t, got.state) != "failed" {
		t.Fatalf("adopting the failed cluster changed its state or errored: %v", errs)
	}
	if platform.sent(http.MethodPost, "") != 1 || platform.sent(http.MethodPatch, "") != 0 || platform.sent(http.MethodDelete, "") != 0 {
		t.Error("the adopt apply wrote to the platform")
	}
}

func TestCreateWaitWithAnotherUIDWarnsUnderKeep(t *testing.T) {
	t.Parallel()
	const held, other = "00000000-0000-4000-8000-000000000009", "00000000-0000-4000-8000-000000000123"
	ctx := context.Background()
	for _, keep := range []bool{false, true} {
		r := &clusterResource{}
		raw, s := testValue(t, r, existingCluster(map[string]tftypes.Value{"uid": str(held)}))
		resp := resource.CreateResponse{State: tfsdk.State{Raw: raw, Schema: s.Schema}}
		freshPrivate(t, &resp.Private, nil)
		if d := recordUID(ctx, resp.Private, held); d.HasError() {
			t.Fatal(d)
		}
		err := failedClusterWait{error: errors.New("the cluster reads `failed`"), uid: other, reason: "RESERVATION_FAILED"}
		reportClusterCreateWait(ctx, &resp, keep, true, failedCreateMark{}, clusterCreateWaitSummary, err)
		if resp.Diagnostics.HasError() == keep {
			t.Errorf("keep %t: another UID's failure gave %s", keep, diagText(resp.Diagnostics))
		}
		var got clusterModel
		if d := resp.State.Get(ctx, &got); d.HasError() {
			t.Fatal(d)
		}
		if got.State.ValueString() == failedState || got.UID.ValueString() != held || heldUID(ctx, resp.Private) != held {
			t.Errorf("keep %t: state %s UID %s, want the held UID and no failure", keep, got.State, got.UID)
		}
	}
}

// A run whose create timeout or interrupt ends inside the failure window
// records nothing, keeps the pending provenance, says a same-configuration
// plan retries and names what stopped it.
func TestPendingCreateFailureInsideTheWindowRecordsNothing(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		interrupted bool
		cause       string
	}{
		{false, "this run's create timeout ended first"},
		{true, "this run was interrupted first"},
	} {
		ctx := context.Background()
		pending := pendingCreate{UID: "held", Execution: "original"}
		observed := &clusterCreateObservation{latest: clusterNow{found: true, uid: pending.UID, state: k0rdent.ClusterStateFailed,
			execution: pending.Execution, status: k0rdent.OperationStatusFailed, completed: time.Now(), reason: "RESERVATION_FAILED"}}
		private := memPrivate{}
		if ds := recordPendingCreate(ctx, private, pending); ds.HasError() {
			t.Fatal(ds)
		}
		var diags diag.Diagnostics
		err := failedClusterWait{error: stoppedWaiting{what: "the cluster", interrupted: tc.interrupted,
			failing: platformRefusal{"failed"}}, uid: pending.UID}
		if !reportPendingCreateFailure(ctx, pending, observed, private, err, 2*time.Minute, &diags) {
			t.Fatal("the pending create's own failure inside the window wasn't reported")
		}
		text := strings.Join(strings.Fields(diagText(diags)), " ")
		if !diags.HasError() || !strings.Contains(text, "Plan again with the same configuration") || strings.Contains(text, "-replace") ||
			strings.Contains(text, "allow_replace") || !strings.Contains(text, tc.cause) {
			t.Errorf("interrupted %t, want %q:\n%s", tc.interrupted, tc.cause, text)
		}
		if !failedCreate(ctx, private).missing() || pendingCreateOf(ctx, private) != pending {
			t.Error("a failure inside the window recorded a mark or cleared the pending provenance")
		}
	}
}

// A failure without a completion time can't be recorded, so no caller may
// classify it, promise replacement or clear the pending provenance.
func TestAFailureWithoutACompletionTimeRecordsNothing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pending := pendingCreate{UID: "held", Execution: "original"}
	observed := &clusterCreateObservation{latest: clusterNow{found: true, uid: pending.UID, state: k0rdent.ClusterStateFailed,
		execution: pending.Execution, status: k0rdent.OperationStatusFailed, reason: "RESERVATION_FAILED"}}
	private := memPrivate{}
	if ds := recordPendingCreate(ctx, private, pending); ds.HasError() {
		t.Fatal(ds)
	}
	var diags diag.Diagnostics
	err := failedClusterWait{error: errors.New("create failed"), uid: pending.UID, reason: "RESERVATION_FAILED"}
	if reportPendingCreateFailure(ctx, pending, observed, private, err, time.Minute, &diags) || len(diags) != 0 {
		t.Errorf("a failure without a completion time was classified: %v", diags)
	}
	if pendingCreateOf(ctx, private) != pending {
		t.Error("the pending provenance was cleared without a mark")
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
	var marks map[string][]byte
	if err := json.Unmarshal(got.private, &marks); err != nil {
		t.Fatal(err)
	}
	uid, ok := platform.body["uid"].(string)
	if !ok {
		t.Fatal("the platform fixture has no UID")
	}
	var pending pendingCreate
	if err := json.Unmarshal(marks[pendingCreateKey], &pending); err != nil ||
		pending != (pendingCreate{UID: uid, Execution: "original"}) {
		t.Errorf("pending create = %+v (%v), want the polled execution", pending, err)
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
