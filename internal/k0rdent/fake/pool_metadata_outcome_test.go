package fake

import (
	"net/http"
	"reflect"
	"testing"
)

func cancelPoolChange(t *testing.T, s *state, body string) {
	t.Helper()
	code, out := call(t, s.updateCluster, http.MethodPatch, "c", body)
	if code != http.StatusAccepted {
		t.Fatalf("update returned %d %v", code, out)
	}
	op := object(t, out["operation"])
	if code, out := call(t, s.cancelCluster, http.MethodPost, "c", `{"executionId":"`+op["executionId"].(string)+`"}`); code != http.StatusAccepted {
		t.Fatalf("cancel returned %d %v", code, out)
	}
}

// A cancel that arrives too late lets the change finish as a success would.
func TestCancelLosingPoolMetadataChangeCommitsTheSets(t *testing.T) {
	s := newState()
	createTraining(t, s, cancelLoses, `[{"id":"gpu-workers","labels":{"role":"gpu"}}]`)
	cancelPoolChange(t, s, `{"nodePools":[{"id":"gpu-workers","labels":{"role":"batch"},"taints":[]}]}`)
	settled := settleNow(t, s)
	pool := poolBody(t, settled, "gpu-workers")
	op := object(t, settled["operation"])
	if settled["state"] != "active" || op["status"] != "succeeded" || pool["targetLabels"] != nil || pool["targetTaints"] != nil ||
		!reflect.DeepEqual(pool["labels"], map[string]any{"role": "batch"}) || pool["taints"] != nil {
		t.Fatalf("settled %v with operation %v and pool %v, want active, succeeded, role=batch, no taints and no targets",
			settled["state"], op["status"], pool)
	}
}

func TestPoolMetadataFailureReportsAContractReason(t *testing.T) {
	s := newState()
	createTraining(t, s, poolMetadataFails, `[]`)
	if code, out := call(t, s.updateCluster, http.MethodPatch, "c", `{"nodePools":[{"id":"gpu-workers","labels":{"role":"gpu"}}]}`); code != http.StatusAccepted {
		t.Fatalf("update returned %d %v", code, out)
	}
	op := object(t, settleNow(t, s)["operation"])
	if op["reason"] != "INVALID_CONFIGURATION" || op["message"] == "" {
		t.Fatalf("the failed operation reads %v, want reason INVALID_CONFIGURATION and a message", op)
	}
}

// The contract settles the cluster `failed` when the previous sets can't be
// confirmed back in place, and when a cancel came before the change ran.
func TestPoolMetadataChangeSettlesFailed(t *testing.T) {
	for _, tc := range []struct {
		name, marker, op, reason string
		cancel                   bool
	}{
		{name: "rollback unconfirmed after a failure", marker: poolMetadataFails + " " + poolMetadataRollbackUnconfirmed, op: "failed", reason: "INTERNAL"},
		{name: "rollback unconfirmed after a cancel", marker: poolMetadataRollbackUnconfirmed, op: "cancelled", reason: "INTERNAL", cancel: true},
		{name: "cancel before the change ran", marker: poolMetadataCancelEarly, op: "cancelled", reason: "CANCELLED", cancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newState()
			before := poolBody(t, createTraining(t, s, tc.marker, `[{"id":"gpu-workers","labels":{"role":"gpu"}}]`), "gpu-workers")
			const change = `{"nodePools":[{"id":"gpu-workers","labels":{"role":"batch"}}]}`
			if tc.cancel {
				cancelPoolChange(t, s, change)
			} else if code, out := call(t, s.updateCluster, http.MethodPatch, "c", change); code != http.StatusAccepted {
				t.Fatalf("update returned %d %v", code, out)
			}
			settled := settleNow(t, s)
			pool := poolBody(t, settled, "gpu-workers")
			op := object(t, settled["operation"])
			if settled["state"] != "failed" || settled["stateReason"] != tc.reason || op["status"] != tc.op ||
				!reflect.DeepEqual(pool["labels"], before["labels"]) || pool["targetLabels"] != nil {
				t.Fatalf("settled %v (%v) with operation %v and pool %v, want failed (%s), %s and the previous labels",
					settled["state"], settled["stateReason"], op["status"], pool, tc.reason, tc.op)
			}
		})
	}
}
