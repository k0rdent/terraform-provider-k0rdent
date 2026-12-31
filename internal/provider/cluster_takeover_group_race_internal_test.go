package provider

import (
	"strings"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

func TestClusterTakeoverRefusesGroupChangeAfterFailedCreate(t *testing.T) {
	t.Parallel()
	w := start(t, ownership.Cluster, ownership.NoRow, ownership.FailingCreate, ownership.TokenProof)
	w.securityGroup("external")
	w.securityGroup("configured")
	w.set(map[string]any{nameSecurityGroups: []any{"configured"}})
	var trace []any
	w.between = func() {
		w.editOperation(func(c, op map[string]any) {
			// The final plan, lookup and input check see the failed create.
			// The first poll sees a group change made by someone else.
			if len(trace) >= 3 {
				c["state"], c["securityGroups"] = settledState, []any{"external"}
				delete(c, "stateReason")
				delete(c, "stateMessage")
				op["executionId"], op["status"] = "external-groups", "succeeded"
				op["startedAt"] = time.Now().UTC().Format(time.RFC3339Nano)
				delete(op, "stages")
			}
			trace = append(trace, c["state"])
		})
	}
	done := w.step()
	t.Logf("cluster reads %v, action %q, writes %q, apply errors %q", trace, done.action, w.sent(), done.applyErrs)
	if len(trace) < 4 || trace[2] != failedState || trace[3] != settledState {
		t.Fatalf("the outside change did not overtake the failed create: %v", trace)
	}
	if len(done.planErrs) != 0 || len(done.applyErrs) == 0 || done.row != nil || w.sent() != "" {
		t.Fatalf("want an apply error without writes or a row, got plan errors %q, apply errors %q, row present %t and writes %q",
			done.planErrs, done.applyErrs, done.row != nil, w.sent())
	}
	containsAll(t, "the apply error", strings.Join(done.applyErrs, "\n"), "external-groups", "adopt_only", "terraform destroy")
	w.between = nil
	w.p.showTheTruth()
	w.tearsDown()
}
