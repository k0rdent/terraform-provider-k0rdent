package provider

import (
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

const recoverySettlementOwner = "pipeline"

// The same unmarked create reaches active at preflight in both cases.
// Only the mixed plan promises an edit that confirmation can't authorize.
func TestClusterRecoveryMissingLifecycle(t *testing.T) {
	t.Run("pure wait", func(t *testing.T) {
		got := recoverySettlementMissingState(t, recoverySettlementOwner)
		if len(got.applied.diags) != 0 {
			t.Fatalf("unexpected diagnostics for a pure wait: %s", protoDiagText(got.applied.diags))
		}
		conforms(t, got.plan.state, got.applied.state)
	})
	t.Run("pending tag edit", func(t *testing.T) {
		got := recoverySettlementMissingState(t, "release")
		errs := diagnosticErrors(got.applied.diags)
		if len(errs) == 0 {
			t.Error("apply reported success with the original tags after planning a new owner")
			conforms(t, got.plan.state, got.applied.state)
			return
		}
		text := strings.ToLower(strings.Join(errs, "\n"))
		if !strings.Contains(text, "lifecycle") && !strings.Contains(text, "readiness") && !strings.Contains(text, "ready") && !strings.Contains(text, "no state") && !strings.Contains(text, "missing state") {
			t.Errorf("expected an error explaining why readiness couldn't be confirmed, got %v", errs)
		}
	})
}

func recoverySettlementMissingState(t *testing.T, owner string) keptResult {
	t.Helper()
	original := func(body map[string]any) {
		body["tags"] = map[string]string{"team": "ml", "owner": recoverySettlementOwner}
	}
	p := &keptPlatform{reads: []func(map[string]any){
		func(body map[string]any) {
			creatingUnderItsCreate(body)
			original(body)
		},
		original, // Preflight sees active.
		func(body map[string]any) {
			original(body)
			noLifecycleState(body)
		},
		original, // An extra poll would incorrectly recover a ready cluster.
	}}
	run := keptRun{
		state:  creatingState,
		record: createRecord{UID: identityHeld, Execution: pendingExecution},
		base:   map[string]tftypes.Value{"tags": intentTags(recoverySettlementOwner)},
	}
	if owner != recoverySettlementOwner {
		run.change = map[string]tftypes.Value{"tags": intentTags(owner)}
	}
	got := run.run(t, p)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.gets != 3 || len(p.writes) != 0 {
		t.Errorf("expected refresh, preflight and confirmation only, got %d cluster reads and writes %v", p.gets, p.writes)
	}
	if r3Marker(t, got.plan.private) || recoveryValue(t, got.plan.state, nameState).IsKnown() {
		t.Fatal("expected an unmarked recovery with lifecycle unknown in the plan")
	}
	checkPreflightTags(t, got.plan.state, owner)
	checkResumeDisplayIdentity(t, got.applied)
	checkPreflightTags(t, got.applied.state, recoverySettlementOwner)
	if state := recoveryValue(t, got.applied.state, nameState); !state.IsNull() {
		t.Errorf("confirmation omitted lifecycle, got state %s, want null", state)
	}
	return got
}
