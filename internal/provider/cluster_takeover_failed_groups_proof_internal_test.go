package provider

import (
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

func TestAccOwnership_FailedTakeoverGroupRetryEvidence(t *testing.T) {
	cli := cliUnderTest(t)
	built := groupsStopATakeover(t, ownership.TokenProof, cli)
	unbuilt := groupsFailOnAFailedCreate(t, cli)
	good, bad := failedGroupObservation(t, built), failedGroupObservation(t, unbuilt)
	if !reflect.DeepEqual(good, bad) {
		t.Fatalf("group failure observations differ: previously active %v, never built %v", good, bad)
	}
	for _, tc := range []struct {
		name string
		w    *ownedWorld
	}{{"previously active", built}, {"never built", unbuilt}} {
		t.Run(tc.name, func(t *testing.T) {
			w := tc.w
			for _, skip := range []bool{false, true} {
				w.skipRefresh = skip
				out := w.step()
				if len(out.planErrs) != 0 || len(out.applyErrs) == 0 || out.row != nil || w.sent() != "" {
					t.Fatalf("skip refresh %t: errors %q %q, row present %t, writes %q", skip, out.planErrs, out.applyErrs, out.row != nil, w.sent())
				}
				containsAll(t, "retry error", strings.Join(out.applyErrs, "\n"), "doesn't show whether", "No state was recorded")
				t.Logf("skip refresh %t: apply refused, no row, no write", skip)
			}
			w.p.must(http.MethodPatch, w.path(), map[string]any{fieldSecurityGroups: w.heldGroups()})
			w.p.await(w.path(), settledState)
			t.Logf("resending the same groups directly yields state %q", w.liveState())
		})
	}
	built.skipRefresh = false
	if done := built.step(); done.failed() || built.sent() != "" {
		t.Fatalf("takeover after operator repair: errors %q %q, writes %q", done.planErrs, done.applyErrs, built.sent())
	}
	built.holds(built.uid)
}

func failedGroupObservation(t *testing.T, w *ownedWorld) []any {
	t.Helper()
	live := w.p.must(http.MethodGet, w.path()+"?includeStages=true", nil)
	op := asMap(live["operation"])
	// The execution ID and timestamps identify the last operation. This fixture
	// omits the stages that would identify what the operation did.
	if op["executionId"] == nil || op["stages"] != nil || live["state"] != failedState {
		t.Fatalf("expected a failed operation without stages, got state %v, operation %v", live["state"], op)
	}
	t.Logf("GET state=%v, control plane=%v, operation=%v, groups=%v", live["state"], live["controlPlane"], op, live[fieldSecurityGroups])
	return []any{live["state"], live["controlPlane"], op["reason"], op["message"], live[fieldSecurityGroups]}
}
