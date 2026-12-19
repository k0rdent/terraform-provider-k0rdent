package provider

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Only the POST identifies the successful execution. The poll and readback
// omit the operation, then refresh reports a failure under that same ID.
func TestClusterSuccessOnlyInCreatePOSTWithKeptFailedReadback(t *testing.T) {
	t.Parallel()
	p := hardwarePlatform(t, "cluster")
	var reads atomic.Int32
	p.answer = func(r *http.Request, body map[string]any) {
		if r.Method == http.MethodPost {
			body["state"] = settledState
			body["operation"] = map[string]any{
				"executionId": pendingExecution,
				"status":      "succeeded",
				"completedAt": pendingCompleted.Format(time.RFC3339),
			}
			return
		}
		if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/"+p.id) || body["state"] == "" {
			return
		}
		delete(body, "operation")
		switch reads.Add(1) {
		case 1:
			body["state"] = settledState
		case 2:
			body["state"], body["stateReason"] = failedState, "RESERVATION_FAILED"
		default:
			reportEvidenceFailure(body)
		}
	}
	run, created := startEvidenceCreate(t, p, "5s")
	if n := reads.Load(); n != 2 {
		t.Fatalf("got %d cluster reads after the POST, want one active poll and one failed readback", n)
	}
	checkEvidenceRow(t, p, created, failedState)
	checkNoFailedCreateEvidence(t, created.private)
	text := protoDiagText(created.diags)
	if strings.Contains(text, failedCreateSummary) || !strings.Contains(text, "The cluster reported failure after becoming active") {
		t.Errorf("expected a warning about failure after activation, got %s", text)
	}
	_, plan := planEvidenceRecovery(t, run, p, created)
	checkOrdinaryRecoveryPlan(t, plan)
}
