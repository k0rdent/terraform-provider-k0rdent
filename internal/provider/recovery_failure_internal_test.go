package provider

import (
	"net/http"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestRecoveryFailureChange(t *testing.T) {
	for _, which := range []string{"otherExecution", "cancel", "newCompletion", "updating"} {
		t.Run(which, func(t *testing.T) {
			p := &identityAPI{groups: []any{}}
			p.onGet = func(n int, body map[string]any) int {
				failedUnderItsCreate(body)
				if n >= 3 {
					return changeFailedOperation(t, body, which)
				}
				return http.StatusOK
			}
			resp, record := updatePending(t, p, map[string]tftypes.Value{"display_name": str("new")})
			if len(p.writes()) != 0 || !resp.Diagnostics.HasError() {
				t.Errorf("writes %v, failed=%t: %s", p.writes(), record.failed(), diagText(resp.Diagnostics))
			}
		})
	}
}

func TestRecoveryFailedMetadata(t *testing.T) {
	for _, mode := range []string{"kept", "cancelled", "noProof", "wait"} {
		t.Run(mode, func(t *testing.T) { checkRecoveryFailedMetadata(t, mode) })
	}
}

func checkRecoveryFailedMetadata(t *testing.T, mode string) {
	p := &keptPlatform{}
	p.reads = []func(map[string]any){func(body map[string]any) {
		failedUnderItsCreate(body)
		if mode == "cancelled" {
			body["stateReason"] = "CANCELLED"
		}
		if len(p.writes) > 0 {
			body["displayName"] = "new"
		}
	}}
	run := keptRun{state: "creating", record: createRecord{UID: identityHeld, Execution: pendingExecution}, change: map[string]tftypes.Value{"display_name": str("new")}}
	if mode == "kept" || mode == "noProof" {
		run.base = map[string]tftypes.Value{onFailedAttribute: str("keep")}
	}
	if mode == "noProof" {
		run.record.Execution = ""
	}
	if mode == "cancelled" || mode == "wait" {
		// The create provably failed, so the change goes to a new cluster.
		run.planOnly = true
		plan := run.run(t, p).plan
		if len(p.sent()) != 0 || len(plan.replace) != 1 || plan.replace[0].String() != tftypes.NewAttributePath().WithAttributeName(nameState).String() {
			t.Errorf("writes %v, replacement paths %v, want only the failed cluster state", p.sent(), plan.replace)
		}
		return
	}
	result := run.run(t, p)
	if len(p.sent()) != 1 || len(diagnosticErrors(result.applied.diags)) != 0 || stateOf(t, result.applied.state) != "failed" {
		t.Errorf("metadata writes %v: %s", p.sent(), protoDiagText(result.applied.diags))
	}
}

func changeFailedOperation(t *testing.T, body map[string]any, which string) int {
	t.Helper()
	op, ok := body["operation"].(map[string]any)
	if !ok {
		t.Error("expected an operation object")
		return http.StatusInternalServerError
	}
	switch which {
	case "otherExecution":
		op["executionId"] = "other"
	case "cancel":
		body["stateReason"] = "CANCELLED"
	case "newCompletion":
		op["completedAt"] = "2026-12-11T00:00:00Z"
	case "updating":
		body["state"] = "updating"
	}

	return http.StatusOK
}
