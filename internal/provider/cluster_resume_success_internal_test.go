package provider

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestClusterMixedResumeConfirmationFailureRetiresCreateExecution(t *testing.T) {
	t.Parallel()
	const confirmRead = 5 // One refresh GET and four apply GETs.
	const observedName, plannedName = "settled name", "planned name"
	withToken := func(body map[string]any) {
		body["tags"] = map[string]any{createTokenTag(): refreshSuccessToken}
	}
	creating := func(body map[string]any) {
		creatingUnderItsCreate(body)
		withToken(body)
	}
	p := &keptPlatform{
		reads: []func(map[string]any){
			creating, // Refresh.
			creating, // Apply preflight.
			func(body map[string]any) { // The active poll sees the original execution succeed.
				withToken(body)
				body["operation"] = map[string]any{
					"executionId": pendingExecution, "status": "succeeded", "completedAt": pendingCompleted.Format(time.RFC3339),
				}
			},
			func(body map[string]any) { // Settled readback, with no operation reported.
				withToken(body)
				body["displayName"] = observedName
			},
		},
		readFailures: map[int]int{confirmRead: http.StatusInternalServerError},
	}
	pins := memPrivate{r3UnsettledKey: []byte("true")}
	if ds := tagsKey.set(t.Context(), pins, proofFor(refreshSuccessToken, "")); ds.HasError() {
		t.Fatal(ds)
	}
	held := createRecord{UID: identityHeld, Execution: pendingExecution, TagDigest: tokenDigest(refreshSuccessToken)}
	got := keptRun{
		state: creatingState, record: held, legacy: pins,
		change: map[string]tftypes.Value{nameDisplayName: str(plannedName)},
	}.run(t, p)

	p.mu.Lock()
	reads := p.gets
	p.mu.Unlock()
	if writes := p.sent(); reads != confirmRead || len(writes) != 0 {
		t.Errorf("got %d cluster GETs and writes %v, want %d cluster GETs and no writes", reads, writes, confirmRead)
	}
	if state := recoveryValue(t, got.plan.state, nameState); state.IsKnown() {
		t.Errorf("planned lifecycle state = %s, want unknown until settlement", state)
	}
	if name := recoveryValue(t, got.plan.state, nameDisplayName); !name.Equal(str(plannedName)) {
		t.Errorf("planned display_name = %s, want %q", name, plannedName)
	}
	if planned := protocolCreateRecord(t, got.plan.private); planned != held || !r3Marker(t, got.plan.private) {
		t.Errorf("plan lost the pending create or its marker: %+v", planned)
	}
	if errs := diagnosticErrors(got.applied.diags); len(errs) != 1 ||
		!strings.HasPrefix(errs[0], "Could not confirm the cluster state: The platform answered 500 Internal Server Error.") {
		t.Errorf("expected one cluster confirmation error for HTTP 500, got %v", errs)
	}
	if name := recoveryValue(t, got.applied.state, nameDisplayName); !name.Equal(str(observedName)) {
		t.Errorf("recorded display_name = %s, want %q from the settled readback", name, observedName)
	}
	held.Execution = ""
	checkRefreshSuccessRow(t, got.applied.state, got.applied.private, settledState, held)
	if r3Marker(t, got.applied.private) {
		t.Error("apply kept the unfinished create marker after settlement")
	}
}

func TestClusterSuccessDuringAdoptOnlyApplyRetiresTheCreateExecution(t *testing.T) {
	t.Parallel()
	p := &keptPlatform{reads: []func(map[string]any){
		failedWithLegacyToken,
		failedWithLegacyToken,
		func(body map[string]any) {
			body["tags"] = map[string]any{createTokenTag(): refreshSuccessToken}
			body["operation"] = map[string]any{
				"executionId": pendingExecution, "status": "succeeded", "completedAt": pendingCompleted.Format(time.RFC3339),
			}
		},
		failedWithLegacyToken,
	}}
	record := refreshSuccessRecord()
	record.CompletedAt = pendingCompleted
	got := keptRun{
		state:  failedState,
		record: record,
		base:   map[string]tftypes.Value{createTokenAttribute: str(refreshSuccessToken)},
		change: map[string]tftypes.Value{adoptOnlyAttribute: tftypes.NewValue(tftypes.Bool, true)},
	}.run(t, p)
	if errs := diagnosticErrors(got.applied.diags); len(errs) != 0 {
		t.Fatalf("adopt-only apply returned errors: %v", errs)
	}
	if !recoveryValue(t, got.applied.state, adoptOnlyAttribute).Equal(tftypes.NewValue(tftypes.Bool, true)) {
		t.Fatal("apply did not record adopt_only")
	}
	p.mu.Lock()
	reads := p.gets
	p.mu.Unlock()
	if reads != 3 {
		t.Fatalf("expected two failed reads and a successful apply confirmation, got %d reads", reads)
	}
	want := refreshSuccessRecord()
	want.Execution = ""
	checkRefreshSuccessRow(t, got.applied.state, got.applied.private, failedState, want)

	run := newProtocolRun(t, p.server(t).URL, clusterResourceSuffix, map[string]tftypes.Value{
		"id": str("c1"), "cluster_type": str("/v1/regions/test/compute/cluster-types/test"),
		"display_name": str("old"), "node_pool": workersValue(1),
		onCreateTimeoutAttribute: str(createTimeoutKeeps), createTokenAttribute: str(refreshSuccessToken),
		adoptOnlyAttribute: tftypes.NewValue(tftypes.Bool, false),
	}, map[string]string{"create": "5s", "update": "5s", "delete": "5s"})
	fresh, private := run.read(got.applied.state, got.applied.private)
	next := run.plan(fresh, private)
	if len(next.replace) != 0 || recoveryValue(t, next.state, nameState).IsKnown() {
		t.Errorf("expected in-place recovery after the contradictory failure, got replacement paths %v and warnings %v", next.replace, next.warnings)
	}
	checkOrdinaryRecoveryPlan(t, next)
	if writes := p.sent(); len(writes) != 0 {
		t.Errorf("expected no writes, got %v", writes)
	}
}

func TestClusterSuccessDuringResumeRetiresTheCreateExecution(t *testing.T) {
	t.Parallel()
	const past = "2026-01-01T00:00:00Z"
	const token = "durable-token"
	// Keep the UID, token and execution fixed when the platform reverses its verdict.
	answer := func(state, status, completed string) func(map[string]any) {
		return func(body map[string]any) {
			body["state"] = state
			body["tags"] = map[string]any{createTokenTag(): token}
			body["operation"] = map[string]any{
				"executionId": pendingExecution, "status": status, "completedAt": completed,
			}
		}
	}
	failed := answer(failedState, "failed", past)
	p := &keptPlatform{reads: []func(map[string]any){
		failed,
		answer(failedState, "failed", "2099-01-01T00:00:00Z"),
		answer("active", "succeeded", past),
		failed,
	}}
	config := map[string]tftypes.Value{
		"id": str("c1"), "cluster_type": str("/v1/regions/test/compute/cluster-types/test/"),
		"display_name": str("old"), "node_pool": workersValue(1),
		onCreateTimeoutAttribute: str(createTimeoutKeeps), createTokenAttribute: str(token),
	}
	limits := map[string]string{"create": "5s", "update": "5s", "delete": "5s"}
	got := keptRun{
		state:  failedState,
		record: createRecord{UID: identityHeld, Execution: pendingExecution, TokenSent: true, TagDigest: tokenDigest(token)},
		base:   map[string]tftypes.Value{createTokenAttribute: str(token)},
		change: config, limits: limits,
	}.run(t, p)

	text := protoDiagText(got.applied.diags)
	if len(diagnosticErrors(got.applied.diags)) != 1 || !strings.Contains(text, "The cluster is still failed: ") ||
		strings.Contains(text, failedCreateSummary) {
		t.Fatalf("expected an ordinary failed cluster error, got %s", text)
	}
	if state := protoStateOf(t, got.applied.state); state != failedState {
		t.Fatalf("apply recorded %q, want failed", state)
	}
	if got.record.UID != identityHeld || !got.record.TokenSent || got.record.TagDigest != tokenDigest(token) {
		t.Errorf("resume lost ownership evidence in %+v", got.record)
	}
	if got.record.Execution != "" || !got.record.CompletedAt.IsZero() {
		t.Errorf("resume retained the successful create as failure evidence in %+v", got.record)
	}

	// Carry the failed apply's actual private state through refresh and planning.
	run := newProtocolRun(t, p.server(t).URL, clusterResourceSuffix, config, limits)
	state, private := run.read(got.applied.state, got.applied.private)
	plan := run.plan(state, private)
	if len(plan.replace) != 0 {
		t.Errorf("the next plan replaces the cluster on %v", plan.replace)
	}
	if !strings.Contains(strings.Join(plan.warnings, "\n"), "couldn't confirm that the original create operation failed") {
		t.Errorf("expected ordinary recovery in the next plan, got %v", plan.warnings)
	}
	if writes := p.sent(); len(writes) != 0 {
		t.Errorf("expected no writes, got %v", writes)
	}
}
