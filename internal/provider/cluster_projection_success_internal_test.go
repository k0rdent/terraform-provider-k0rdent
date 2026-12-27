package provider

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

// Only preflight sees the original create succeed. The VPC failure mustn't
// let a later contradictory read turn that success into replacement evidence.
func TestClusterSuccessProjectionFailureDuringPreflight(t *testing.T) {
	t.Parallel()
	api := &preflightVPCAPI{t: t}
	run, prior, proof := newPreflightVPCRun(t, api)
	plan := run.plan(prior, proof)
	api.checkReads(t, "cluster creating", "list VPCs")
	if len(plan.replace) != 0 || plan.state.Equal(prior) || !onlyResume(plan.state, prior) {
		t.Fatal("expected an in-place wait without edits")
	}
	if record := protocolCreateRecord(t, plan.private); !record.pending() || record.Execution != pendingExecution {
		t.Fatalf("expected the original execution to be pending, got %+v", record)
	}

	applyRun, reads := projectionFailureRun(t, run)
	got := applyRun.apply(t.Context(), prior, plan)
	reads.checkReads(t, "cluster succeeded", "VPC list refused")
	containsAll(t, "preflight error", strings.Join(diagnosticErrors(got.diags), "\n"), "list the VPCs", "403")
	checkResumeDisplayIdentity(t, got)
	checkNoFailedCreateEvidence(t, got.private)

	fresh, private := applyRun.read(got.state, got.private)
	retry := applyRun.plan(fresh, private)
	checkOrdinaryRecoveryPlan(t, retry)
	if len(retry.replace) != 0 || recoveryValue(t, retry.state, nameState).IsKnown() {
		t.Fatal("expected an in-place wait after the contradictory failure")
	}
	recovered := applyRun.apply(t.Context(), fresh, retry)
	if errs := diagnosticErrors(recovered.diags); len(errs) != 1 || !strings.Contains(errs[0], "The cluster is still failed") {
		t.Errorf("expected ordinary failed cluster recovery, got %s", protoDiagText(recovered.diags))
	}
	checkNoFailedCreateEvidence(t, recovered.private)
	fresh, private = applyRun.read(recovered.state, recovered.private)
	next := applyRun.plan(fresh, private)
	if len(next.replace) != 0 {
		t.Errorf("the next plan replaces the cluster on %v", next.replace)
	}
	checkOrdinaryRecoveryPlan(t, next)
}

func projectionFailureRun(t *testing.T, planned *protocolRun) (*protocolRun, *preflightVPCAPI) {
	t.Helper()
	api := &preflightVPCAPI{t: t}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == identityPath:
			body := keptPlatformBody()
			if len(api.reads) == 0 {
				api.reads = append(api.reads, "cluster succeeded")
				body["operation"] = map[string]any{
					"executionId": pendingExecution, "status": "succeeded", "completedAt": pendingCompleted.Format(time.RFC3339),
				}
			} else {
				api.reads = append(api.reads, "cluster failed")
				reportEvidenceFailure(body)
			}
			writeJSON(w, body)
		case r.Method == http.MethodGet && r.URL.Path == preflightVPCPath:
			if len(api.reads) == 1 {
				api.reads = append(api.reads, "VPC list refused")
				writeTestError(t, w, http.StatusForbidden, "VPC lookup denied")
				return
			}
			writeJSON(w, map[string]any{"vpcs": []any{}, "totalCount": 0})
		default:
			api.ServeHTTP(w, r)
		}
	})
	provider := &protocolHandlerProvider{t: t, handler: handler,
		aiProvider: &aiProvider{version: "test", lookupEnv: envMap(saEnv(nil))}}
	run := newProtocolRunWithProvider(t, "http://127.0.0.1", clusterResourceSuffix, nil, nil, provider)
	run.config = planned.config.Copy()
	return run, api
}
