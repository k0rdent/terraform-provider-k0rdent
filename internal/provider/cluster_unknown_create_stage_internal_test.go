package provider

import (
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

func TestClusterUnknownStageCannotProveFailedCreate(t *testing.T) {
	t.Parallel()
	for _, row := range []ownership.Row{ownership.NoRow, ownership.UnfinishedRow} {
		t.Run(string(row), func(t *testing.T) {
			t.Parallel()
			w := start(t, ownership.Cluster, row, ownership.FailedCreate, ownership.TokenProof)
			w.editOperation(func(_, op map[string]any) {
				op["stages"] = []any{
					map[string]any{"key": "deploying-cluster", "status": "done"},
					map[string]any{"key": "unrecognized-stage", "status": "failed"},
				}
			})
			if row != ownership.NoRow {
				w.row = w.imported()
			}
			for range 2 {
				done := w.step()
				tainted := done.row != nil && done.row.tainted
				t.Logf("action %q, writes %q, row present %t, tainted %t, apply errors %q",
					done.action, w.sent(), done.row != nil, tainted, done.applyErrs)
				if len(done.planErrs) != 0 || len(done.applyErrs) == 0 || done.action == coreReplace || w.sent() != "" ||
					tainted || (done.row == nil) != (row == ownership.NoRow) {
					t.Fatalf("the unknown stage made the cluster eligible for replacement: plan errors %q", done.planErrs)
				}
			}
			w.keeps(w.uid)
			if row == ownership.NoRow {
				w.set(map[string]any{onFailedAttribute: failedKept})
				w.applies()
				w.set(map[string]any{onFailedAttribute: failedWaits})
			}
			done := w.core().destroy(t.Context(), w.row)
			if done.failed() || done.row != nil || w.liveUID() != "" {
				t.Fatalf("destroy left the cluster: plan errors %q, apply errors %q", done.planErrs, done.applyErrs)
			}
		})
	}
}
