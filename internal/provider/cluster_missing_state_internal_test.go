package provider

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestClusterReplacementRefusesReadWithoutState(t *testing.T) {
	t.Parallel()
	record := createRecord{UID: identityHeld, Execution: pendingExecution, CompletedAt: pendingCompleted}
	var sparse atomic.Bool
	var writes atomic.Int32
	platform := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch {
		case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/auth/token"):
			writeTestJSON(t, w, http.StatusOK, map[string]any{"access_token": "t", "token_type": "Bearer", "expires_in": 900})
		case req.Method == http.MethodGet && req.URL.Path == identityPath:
			body := keptPlatformBody()
			body["state"] = failedState
			body["stateReason"] = "RESERVATION_FAILED"
			body["operation"] = map[string]any{
				"executionId": record.Execution, "status": "failed", "completedAt": record.CompletedAt,
			}
			if sparse.Load() {
				delete(body, "state")
			}
			writeTestJSON(t, w, http.StatusOK, body)
		case req.Method == http.MethodGet:
			writeTestJSON(t, w, http.StatusOK, map[string]any{"items": []any{}, "events": []any{}})
		default:
			writes.Add(1)
			writeTestError(t, w, http.StatusBadRequest, "unexpected write")
		}
	}))
	t.Cleanup(platform.Close)

	run := newProtocolRun(t, platform.URL, clusterResourceSuffix, map[string]tftypes.Value{
		"id": str("c1"), "cluster_type": str("/v1/regions/test/compute/cluster-types/test"),
		"display_name": str("old"), "node_pool": workersValue(1),
	}, nil)
	prior, uidPrivate := failedClusterPrior(t, run)
	var keys memPrivate
	if err := json.Unmarshal(uidPrivate, &keys); err != nil {
		t.Fatal(err)
	}
	if ds := record.save(t.Context(), keys); ds.HasError() {
		t.Fatal(ds)
	}
	private, err := json.Marshal(keys)
	if err != nil {
		t.Fatal(err)
	}
	state, private := run.read(prior, private)
	plan := run.plan(state, private)
	if len(plan.replace) == 0 {
		t.Fatal("the failed create did not plan a replacement")
	}

	sparse.Store(true)
	checkMissingClusterStateRefusal(t, run, state, plan.private)
	if decodeErr := json.Unmarshal(plan.private, &keys); decodeErr != nil {
		t.Fatal(decodeErr)
	}
	mark := replacementMark{Region: "test", Project: "test", ID: "c1", UID: identityHeld, Failed: true}
	if ds := replacementKey.set(t.Context(), keys, mark); ds.HasError() {
		t.Fatal(ds)
	}
	private, err = json.Marshal(keys)
	if err != nil {
		t.Fatal(err)
	}
	checkMissingClusterStateRefusal(t, run, state, private)
	if writes.Load() != 0 {
		t.Errorf("the refused deletes sent %d writes, want none", writes.Load())
	}
}

func checkMissingClusterStateRefusal(t *testing.T, run *protocolRun, state tftypes.Value, private []byte) {
	t.Helper()
	got := run.destroy(state, private)
	diagnostics := protoDiagText(got.diags)
	if !got.state.Equal(state) {
		t.Errorf("the refused delete changed the row:\n%s", diagnostics)
	}
	if !strings.Contains(diagnostics, "returned no state") || strings.Contains(diagnostics, "changed since the plan") {
		t.Errorf("the error should name the missing state:\n%s", diagnostics)
	}
}
