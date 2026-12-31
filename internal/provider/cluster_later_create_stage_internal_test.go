package provider

import (
	"net/http"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

func TestClusterLaterCreateStageFailureKeepsUnfinishedRow(t *testing.T) {
	t.Parallel()
	w := start(t, ownership.Cluster, ownership.UnfinishedRow, ownership.FailedLater, ownership.TokenProof)
	if state := rowText(t, w.row, nameState); state == settledState {
		t.Fatalf("the unfinished row already saw the cluster %q", state)
	}
	var created, started any
	w.editOperation(func(c, op map[string]any) {
		created, started = c["createdAt"], op["startedAt"]
		op["stages"] = []any{map[string]any{"key": "bootstrapping-cluster", "status": "failed"}}
	})
	for range 2 {
		done := w.step()
		t.Logf("cluster created at %v, failed operation started at %v, action %q, writes %q", created, started, done.action, w.sent())
		if created == nil || started == nil || created == started || len(done.planErrs) != 0 || done.action == coreReplace || w.sent() != "" ||
			done.row == nil || done.row.tainted || w.boundTo(done.row) != w.uid {
			t.Fatalf("the later failure must keep the existing row: plan errors %q, apply errors %q", done.planErrs, done.applyErrs)
		}
	}
	w.keeps(w.uid)
}

func TestClusterLastOperationOmitsEarlierActiveState(t *testing.T) {
	t.Parallel()
	const created = "2026-01-02T00:00:00Z"
	operation := map[string]any{
		"executionId": "original-create", "status": "failed", "startedAt": created,
		"completedAt": "2026-01-02T00:01:00Z",
		"stages":      []any{map[string]any{"key": "bootstrapping-cluster", "status": "failed"}},
	}
	var first string
	for _, live := range []ownership.Live{ownership.FailedCreate, ownership.Ready} {
		w := start(t, ownership.Cluster, ownership.UnfinishedRow, live, ownership.TokenProof)
		before := w.p.must(http.MethodGet, w.path(), nil)
		want := failedState
		if live == ownership.Ready {
			want = settledState
		}
		if before["state"] != want || rowText(t, w.row, nameState) == settledState {
			t.Fatalf("setup: API state %v, want %q and an unfinished row", before["state"], want)
		}
		w.editOperation(func(c, _ map[string]any) {
			c["state"], c["createdAt"] = failedState, created
			c["stateReason"], c["stateMessage"] = "INTERNAL", "the operation failed"
			c["operation"] = operation
		})
		w.row = w.imported()
		saved := rowText(t, w.row, nameState)
		if saved != failedState {
			t.Fatalf("the import saw %q, want %q", saved, failedState)
		}
		core := w.core()
		var out coreRun
		plan, ok := core.plan(core.start(), w.row, &out)
		record := loadCreateRecord(t.Context(), rawPrivate(w.row.private), w.uid)
		t.Logf("earlier API state %q, import state %q, createdAt %s, operation %v, recorded execution %q, plan %q, writes %q",
			want, saved, created, operation, record.Execution, plan.action, w.sent())
		if !ok || w.sent() != "" {
			t.Fatalf("want a plan without writes, got %q and plan errors %q", w.sent(), out.planErrs)
		}
		if live == ownership.FailedCreate {
			first = plan.action
		} else if first != plan.action {
			t.Fatalf("the same last operation gave different plans: %q and %q", first, plan.action)
		}
	}
}
