package provider

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestClusterSuccessRefreshProjectionAndLegacyReplacement(t *testing.T) {
	t.Parallel()
	t.Run("refresh commits the success", func(t *testing.T) {
		checkLegacyRefreshProjection(t, false)
	})
	t.Run("VPC lookup fails and Terraform discards the refresh", func(t *testing.T) {
		checkLegacyRefreshProjection(t, true)
	})
}

func checkLegacyRefreshProjection(t *testing.T, refuseVPC bool) {
	t.Helper()
	run, api := legacyRefreshProjectionRun(t, refuseVPC)
	prior := withValues(t, run.config.Copy(), map[string]tftypes.Value{
		nameRegion: str("test"), nameProject: str("test"), "uid": str(identityHeld), nameState: str(creatingState),
	})
	// Only the legacy pending key identifies the original execution.
	keys := refreshSuccessKeys(t)
	addRefreshSuccessLegacy(t, keys, false)
	held := refreshSuccessRecord()
	held.Execution = ""
	if ds := createRecordKey.set(t.Context(), keys, held); ds.HasError() {
		t.Fatal(ds)
	}
	private, err := json.Marshal(keys)
	if err != nil {
		t.Fatal(err)
	}
	checkLegacyExecution(t, private, pendingExecution)
	if refuseVPC {
		resp, err := run.ps.ReadResource(t.Context(), &tfprotov6.ReadResourceRequest{
			TypeName: run.typeName, CurrentState: run.dynamic(prior), Private: bytes.Clone(private),
		})
		if err != nil {
			t.Fatal(err)
		}
		api.checkReads(t, "cluster succeeded", "VPC list refused")
		containsAll(t, "refresh error", strings.Join(diagnosticErrors(resp.Diagnostics), "\n"), "list the VPCs", "403")
		// Retry from the last committed row. Neither response field survives the error.
	} else {
		prior, private = run.read(prior, private)
		api.checkReads(t, "cluster succeeded", "list VPCs")
		checkRefreshSuccessRow(t, prior, private, settledState, held)
		checkLegacyExecution(t, private, "")
	}

	failed, after := run.read(prior, private)
	if refuseVPC {
		held.Execution, held.CompletedAt = pendingExecution, pendingCompleted
	}
	checkRefreshSuccessRow(t, failed, after, failedState, held)
	plan := run.plan(failed, after)
	if !refuseVPC {
		if len(plan.replace) != 0 || recoveryValue(t, plan.state, nameState).IsKnown() {
			t.Fatalf("expected an in-place wait after committed success, got replacement paths %v", plan.replace)
		}
		return
	}
	containsAll(t, "replacement warning", strings.Join(plan.warnings, "\n"), "after its create failed", identityHeld)
	if len(plan.replace) != 1 || plan.replace[0].String() != tftypes.NewAttributePath().WithAttributeName(nameState).String() {
		t.Fatalf("expected replacement on state alone, got %v", plan.replace)
	}
}

func legacyRefreshProjectionRun(t *testing.T, refuseVPC bool) (*protocolRun, *preflightVPCAPI) {
	t.Helper()
	api := &preflightVPCAPI{t: t}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == identityPath:
			body := keptPlatformBody()
			if len(api.reads) == 0 {
				api.reads = append(api.reads, "cluster succeeded")
				body["tags"] = map[string]any{createTokenTag(): refreshSuccessToken}
				body["operation"] = map[string]any{
					"executionId": pendingExecution, "status": "succeeded", "completedAt": pendingCompleted.Format(time.RFC3339),
				}
			} else {
				api.reads = append(api.reads, "cluster failed")
				failedWithLegacyToken(body)
			}
			writeJSON(w, body)
		case refuseVPC && len(api.reads) == 1 && r.Method == http.MethodGet && r.URL.Path == preflightVPCPath:
			api.reads = append(api.reads, "VPC list refused")
			writeTestError(t, w, http.StatusForbidden, "VPC lookup denied")
		default:
			api.ServeHTTP(w, r)
		}
	})
	provider := &protocolHandlerProvider{t: t, handler: handler,
		aiProvider: &aiProvider{version: "test", lookupEnv: envMap(saEnv(nil))}}
	run := newProtocolRunWithProvider(t, "http://127.0.0.1", clusterResourceSuffix, map[string]tftypes.Value{
		"id": str("c1"), "cluster_type": str("/v1/regions/test/compute/cluster-types/test"),
		nameDisplayName: str("old"), nameNodePool: workersValue(1), onCreateTimeoutAttribute: str(createTimeoutKeeps),
	}, map[string]string{"create": "5s", "update": "5s", "delete": "5s"}, provider)
	return run, api
}
