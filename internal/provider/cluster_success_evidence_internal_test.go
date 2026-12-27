package provider

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// The poll and readback disagree about the same execution. Keep the failed
// cluster, but don't let a later apply turn that conflict into deletion proof.
func TestKeptCreateSuccessCannotBecomeFailedCreateEvidence(t *testing.T) {
	t.Parallel()
	p := hardwarePlatform(t, "cluster")
	var reads atomic.Int32
	p.answer = func(r *http.Request, body map[string]any) {
		if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/"+p.id) || body["state"] == "" {
			return
		}
		switch reads.Add(1) {
		case 1:
			body["operation"] = map[string]any{"executionId": pendingExecution, "status": "running"}
		case 2:
			body["state"] = settledState
			body["operation"] = map[string]any{"executionId": pendingExecution, "status": "succeeded", "completedAt": pendingCompleted.Format(time.RFC3339)}
		default:
			reportEvidenceFailure(body)
		}
	}
	run, created := startEvidenceCreate(t, p, "5s")
	if n := reads.Load(); n != 3 {
		t.Fatalf("got %d cluster reads after create, want the running poll, successful poll and failed readback", n)
	}
	checkEvidenceRow(t, p, created, failedState)
	checkNoFailedCreateEvidence(t, created.private)
	prior, plan := planEvidenceRecovery(t, run, p, created)
	checkOrdinaryRecoveryPlan(t, plan)
	recovered := run.apply(t.Context(), prior, plan)
	if errs := diagnosticErrors(recovered.diags); len(errs) != 1 || !strings.Contains(protoDiagText(recovered.diags), "The cluster is still failed") {
		t.Errorf("expected ordinary recovery to report the persistent failure, got %s", protoDiagText(recovered.diags))
	}
	checkEvidenceRow(t, p, recovered, failedState)
	checkNoFailedCreateEvidence(t, recovered.private)
	_, next := planEvidenceRecovery(t, run, p, recovered)
	checkOrdinaryRecoveryPlan(t, next)
}

// Without a successful poll, a kept create can still qualify for replacement
// once the original execution fails and the recovery window has passed.
func TestKeptCreateDelayedFailureStillAllowsReplacement(t *testing.T) {
	t.Parallel()
	p := hardwarePlatform(t, "cluster")
	p.setField("operation", map[string]any{"executionId": pendingExecution, "status": "running"})
	run, created := startEvidenceCreate(t, p, "1s")
	checkEvidenceRow(t, p, created, creatingState)
	if record := protocolCreateRecord(t, created.private); !record.pending() || record.Execution != pendingExecution {
		t.Fatalf("expected the original pending execution after timeout, got %+v", record)
	}
	p.setAnswer(func(r *http.Request, body map[string]any) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/"+p.id) {
			reportEvidenceFailure(body)
		}
	})
	prior, plan := planEvidenceRecovery(t, run, p, created)
	containsAll(t, "recovery plan", strings.Join(plan.warnings, "\n"), "The create operation failed")
	recovered := run.apply(t.Context(), prior, plan)
	if errs := diagnosticErrors(recovered.diags); len(errs) != 0 {
		t.Fatalf("recording the delayed failure returned errors: %v", errs)
	}
	checkEvidenceRow(t, p, recovered, failedState)
	record := protocolCreateRecord(t, recovered.private)
	if !record.failed() || record.UID != protocolPrivateUID(t, created.private) || record.Execution != pendingExecution || !record.CompletedAt.Equal(pendingCompleted) {
		t.Fatalf("expected proof of the original failure, got %+v", record)
	}
	fresh, private := run.read(recovered.state, recovered.private)
	next := run.plan(fresh, private)
	if len(next.replace) != 1 || next.replace[0].String() != tftypes.NewAttributePath().WithAttributeName(nameState).String() {
		t.Errorf("replacement paths = %v, want only the failed cluster state", next.replace)
	}
}

func reportEvidenceFailure(body map[string]any) {
	body["stateReason"] = "RESERVATION_FAILED"
	failedUnder(failedState, pendingCompleted.Format(time.RFC3339))(body)
}

func startEvidenceCreate(t *testing.T, p *slowPlatform, timeout string) (*protocolRun, applied) {
	t.Helper()
	t.Cleanup(func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		var writes []string
		for _, request := range p.requests {
			if !strings.HasPrefix(request, http.MethodGet+" ") {
				writes = append(writes, request)
			}
		}
		if len(writes) != 1 || writes[0] != "POST /v1/regions/test/projects/elsewhere/compute/clusters" {
			t.Errorf("expected only the original cluster POST, got %v", writes)
		}
	})
	run := hardwareRun(t, "cluster", p, map[string]tftypes.Value{onCreateTimeoutAttribute: str(createTimeoutKeeps)}, map[string]string{"create": timeout, "update": "5s"})
	null := tftypes.NewValue(run.obj, nil)
	got := run.apply(t.Context(), null, run.plan(null, nil))
	if errs := diagnosticErrors(got.diags); len(errs) != 0 {
		t.Fatalf("kept create returned errors: %v", errs)
	}
	return run, got
}

func planEvidenceRecovery(t *testing.T, run *protocolRun, p *slowPlatform, got applied) (tftypes.Value, protoPlan) {
	t.Helper()
	fresh, private := run.read(got.state, got.private)
	checkEvidenceRow(t, p, applied{state: fresh, private: private}, failedState)
	plan := run.plan(fresh, private)
	if len(plan.replace) != 0 || recoveryValue(t, plan.state, nameState).IsKnown() {
		t.Fatalf("expected an in-place recovery, got replacement paths %v and warnings %v", plan.replace, plan.warnings)
	}
	return fresh, plan
}

func checkOrdinaryRecoveryPlan(t *testing.T, plan protoPlan) {
	t.Helper()
	checkNoFailedCreateEvidence(t, plan.private)
	warnings := strings.Join(plan.warnings, "\n")
	if strings.Contains(warnings, "The create operation failed") || !strings.Contains(warnings, "The provider plans no replacement without proof") {
		t.Errorf("expected recovery without attributing the failure to the create, got %s", warnings)
	}
}

func checkNoFailedCreateEvidence(t *testing.T, private []byte) {
	t.Helper()
	if record := protocolCreateRecord(t, private); record.Execution != "" || !record.CompletedAt.IsZero() {
		t.Errorf("a successful execution still carries create failure evidence: %+v", record)
	}
}

func checkEvidenceRow(t *testing.T, p *slowPlatform, got applied, want string) {
	t.Helper()
	var attrs map[string]tftypes.Value
	if err := got.state.As(&attrs); err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	uid, ok := p.body["uid"].(string)
	tags, hasTags := p.body["tags"].(map[string]any)
	p.mu.Unlock()
	if !ok || uid == "" || !attrs["uid"].Equal(str(uid)) || protocolPrivateUID(t, got.private) != uid || stateOf(t, got.state) != want {
		t.Fatalf("expected the original cluster %q in state %q, got UID %v and state %v", uid, want, attrs["uid"], attrs[nameState])
	}
	var private memPrivate
	if err := json.Unmarshal(got.private, &private); err != nil {
		t.Fatal(err)
	}
	proof, ok := tagsKey.get(t.Context(), private)
	token := createTokenOfFreeform(&tags)
	if !hasTags || token == "" || !ok || proof != proofFor(token, "") {
		t.Fatal("the stored ownership proof doesn't match the original create token")
	}
}
