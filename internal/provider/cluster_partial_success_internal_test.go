package provider

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestClusterSuccessPartialMigrationRetiresExecutionDuringResume(t *testing.T) {
	t.Parallel()
	t.Run("success only in the poll", func(t *testing.T) {
		checkPartialCreateResume(t, false)
	})
	t.Run("readback repeats the success", func(t *testing.T) {
		checkPartialCreateResume(t, true)
	})
}

func checkPartialCreateResume(t *testing.T, repeatSuccess bool) {
	t.Helper()
	// Only the legacy key names the execution. Refresh and preflight still see
	// the cluster creating, so the first success arrives during the resume.
	held := refreshSuccessRecord()
	held.Execution = ""
	legacy := memPrivate{}
	addRefreshSuccessLegacy(t, legacy, false)
	creating := func(body map[string]any) {
		body["state"] = creatingState
		body["tags"] = map[string]any{createTokenTag(): refreshSuccessToken}
	}
	active := func(body map[string]any) {
		body["state"] = settledState
		body["tags"] = map[string]any{createTokenTag(): refreshSuccessToken}
		delete(body, "operation")
	}
	succeeded := func(body map[string]any) {
		active(body)
		body["operation"] = map[string]any{
			"executionId": pendingExecution, "status": "succeeded", "completedAt": pendingCompleted.Format(time.RFC3339),
		}
	}
	readback := active
	if repeatSuccess {
		readback = succeeded
	}
	p := &keptPlatform{reads: []func(map[string]any){
		creating,  // refresh
		creating,  // preflight
		succeeded, // poll
		readback,
	}}
	config := map[string]tftypes.Value{
		"id": str("c1"), "cluster_type": str("/v1/regions/test/compute/cluster-types/test"),
		"display_name": str("old"), "node_pool": workersValue(1),
		onCreateTimeoutAttribute: str(createTimeoutKeeps), createTokenAttribute: str(refreshSuccessToken),
	}
	limits := map[string]string{"create": "5s", "update": "5s", "delete": "5s"}
	got := keptRun{state: creatingState, record: held, legacy: legacy, base: config, limits: limits}.run(t, p)
	if errs := diagnosticErrors(got.applied.diags); len(errs) != 0 {
		t.Fatalf("resume failed: %v", errs)
	}
	checkLegacyExecution(t, got.plan.private, pendingExecution)
	checkLegacyExecution(t, got.applied.private, "")
	// The apply proved that the cluster carries the configured token.
	want := held
	want.OwnDigest = held.TagDigest
	checkRefreshSuccessRow(t, got.applied.state, got.applied.private, settledState, want)

	// Carry the actual apply result into a refresh that contradicts the success.
	p.mu.Lock()
	gets := p.gets
	p.reads = []func(map[string]any){failedWithLegacyToken}
	p.mu.Unlock()
	if gets != 4 {
		t.Fatalf("got %d cluster GETs, want refresh, preflight, poll and readback", gets)
	}
	run := newProtocolRun(t, p.server(t).URL, clusterResourceSuffix, config, limits)
	state, private := run.read(got.applied.state, got.applied.private)
	checkRefreshSuccessRow(t, state, private, failedState, want)
	plan := run.plan(state, private)
	if len(plan.replace) != 0 || recoveryValue(t, plan.state, nameState).IsKnown() {
		t.Errorf("expected an in-place wait, got replacement paths %v and warnings %v", plan.replace, plan.warnings)
	}
	checkOrdinaryRecoveryPlan(t, plan)
	if writes := p.sent(); len(writes) != 0 {
		t.Errorf("expected no writes, got %v", writes)
	}
}

func checkLegacyExecution(t *testing.T, raw []byte, want string) {
	t.Helper()
	var keys memPrivate
	if err := json.Unmarshal(raw, &keys); err != nil {
		t.Fatal(err)
	}
	if got := legacyCreateRecord(t.Context(), keys, identityHeld).Execution; got != want {
		t.Fatalf("legacy create execution = %q, want %q", got, want)
	}
}
