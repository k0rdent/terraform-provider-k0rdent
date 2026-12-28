package provider

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestClusterSuccessDuringPlanningRetiresTheCreateExecution(t *testing.T) {
	t.Parallel()
	run, p, prior, plan := planAfterFailedClusterRefresh(t, pendingExecution)
	checkOrdinaryRecoveryPlan(t, plan)

	got, next := applyAfterClusterPlanSuccess(t, run, p, prior, plan)
	text := protoDiagText(got.diags)
	if len(diagnosticErrors(got.diags)) != 1 || !strings.Contains(text, "The cluster is still failed") ||
		strings.Contains(text, failedCreateSummary) {
		t.Errorf("expected an ordinary failed cluster error, got %s", text)
	}
	checkNoFailedCreateEvidence(t, got.private)
	if len(next.replace) != 0 || recoveryValue(t, next.state, nameState).IsKnown() {
		t.Errorf("expected another in-place wait, got replacement paths %v and warnings %v", next.replace, next.warnings)
	}
	checkOrdinaryRecoveryPlan(t, next)
}

func TestClusterSuccessDuringPlanningPreservesUnrelatedPendingCreate(t *testing.T) {
	t.Parallel()
	run, p, prior, plan := planAfterFailedClusterRefresh(t, "other-execution")
	if record := protocolCreateRecord(t, plan.private); !record.pending() || record.Execution != pendingExecution {
		t.Fatalf("another operation's success retired the pending create: %+v", record)
	}

	got, next := applyAfterClusterPlanSuccess(t, run, p, prior, plan)
	if errs := diagnosticErrors(got.diags); len(errs) != 1 || !strings.Contains(errs[0], failedCreateSummary) {
		t.Errorf("expected the original create failure as an error, got %s", protoDiagText(got.diags))
	}
	record := protocolCreateRecord(t, got.private)
	if !record.failed() || record.Execution != pendingExecution || !record.CompletedAt.Equal(pendingCompleted) {
		t.Errorf("expected the original failure and completion time, got %+v", record)
	}
	if len(next.replace) != 1 || next.replace[0].String() != tftypes.NewAttributePath().WithAttributeName(nameState).String() {
		t.Errorf("expected replacement only for the failed create, got %v", next.replace)
	}
}

// planAfterFailedClusterRefresh refreshes during the failure window. Only the
// planning GET reports success. The UID and completion time stay fixed so the
// next failed read would otherwise match the original create.
func planAfterFailedClusterRefresh(t *testing.T, execution string) (*protocolRun, *slowPlatform, tftypes.Value, protoPlan) {
	t.Helper()
	p := hardwarePlatform(t, "cluster")
	p.setField("operation", map[string]any{"executionId": pendingExecution, "status": "running"})
	run, created := startEvidenceCreate(t, p, "1s")
	checkEvidenceRow(t, p, created, creatingState)

	setPlanSuccessReply(p, reportFailureInsideWindow)
	fresh, private := run.read(created.state, created.private)
	checkEvidenceRow(t, p, applied{state: fresh, private: private}, failedState)
	if record := protocolCreateRecord(t, private); !record.pending() || record.Execution != pendingExecution {
		t.Fatalf("expected a pending create after the failed refresh, got %+v", record)
	}

	setPlanSuccessReply(p, func(body map[string]any) {
		body["state"] = settledState
		body["operation"] = map[string]any{
			"executionId": execution, "status": "succeeded", "completedAt": pendingCompleted.Format(time.RFC3339),
		}
	})
	before := p.sent(http.MethodGet, "/clusters/c1")
	plan := run.plan(fresh, private)
	if p.sent(http.MethodGet, "/clusters/c1") == before {
		t.Fatal("planning never read the successful operation")
	}
	if len(plan.replace) != 0 || recoveryValue(t, plan.state, nameState).IsKnown() {
		t.Fatalf("expected an in-place recovery plan, got %v and %v", plan.replace, plan.warnings)
	}
	return run, p, fresh, plan
}

func applyAfterClusterPlanSuccess(t *testing.T, run *protocolRun, p *slowPlatform, prior tftypes.Value, plan protoPlan) (applied, protoPlan) {
	t.Helper()
	setPlanSuccessReply(p, reportEvidenceFailure)
	before := p.sent(http.MethodGet, "/clusters/c1")
	got := run.apply(t.Context(), prior, plan)
	if p.sent(http.MethodGet, "/clusters/c1") == before {
		t.Fatal("apply never read the contradictory failure")
	}
	checkEvidenceRow(t, p, got, failedState)
	fresh, private := run.read(got.state, got.private)
	checkEvidenceRow(t, p, applied{state: fresh, private: private}, failedState)
	return got, run.plan(fresh, private)
}

func setPlanSuccessReply(p *slowPlatform, answer func(map[string]any)) {
	p.setAnswer(func(r *http.Request, body map[string]any) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/clusters/c1") {
			answer(body)
		}
	})
}
