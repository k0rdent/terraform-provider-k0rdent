package provider

import (
	"context"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

// The platform may return 409 if an earlier request created the cluster first.
// The response may also be lost, or the platform may return 504. A subsequent
// read can find the configured token without identifying which request created
// the cluster. The provider treats this as a takeover, applies pending
// changes, and saves no row on error because Terraform would taint it.

const (
	markNeverSettles = markerPrefix + "never-settles"
	conflictAnswer   = "conflict"
	namedTimeout     = "named 504"
)

func namedCluster() map[string]any { return map[string]any{"clusterId": "thing-1"} }

// unclearAnswers are the answers after which only a read finds the object.
// named is the metadata of a 504 that names it.
func unclearAnswers(t *testing.T, named map[string]any) map[string]func(http.ResponseWriter) {
	timedOut := func(metadata map[string]any) func(http.ResponseWriter) {
		return func(w http.ResponseWriter) {
			writeTestJSON(t, w, http.StatusGatewayTimeout, map[string]any{"error": map[string]any{
				"code": http.StatusGatewayTimeout, "message": "deadline exceeded",
				"details": []any{map[string]any{"reason": "DEADLINE_EXCEEDED", "metadata": metadata}},
			}})
		}
	}
	return map[string]func(http.ResponseWriter){
		"lost answer": func(w http.ResponseWriter) {
			var failed error
			if dropConnection(w, &failed); failed != nil {
				t.Errorf("drop the answer: %v", failed)
			}
		},
		"unnamed 504": timedOut(map[string]any{}),
		namedTimeout:  timedOut(named),
	}
}

// foundCreate is a run whose create the platform answers unclearly.
type foundCreate struct {
	*ownedWorld
	// found is the UID of the cluster that the create finds.
	found string
}

func workerPool(count int) map[string]any {
	return map[string]any{"node_pool": map[string]any{"gpu-workers": map[string]any{"node_count": count}}}
}

// overtaken models an earlier run creating the cluster between this run's
// initial lookup and its create request. earlier holds the
// earlier request's settings.
func overtaken(t *testing.T, answer string, earlier map[string]any) *foundCreate {
	t.Helper()
	w := &foundCreate{ownedWorld: start(t, ownership.Cluster, ownership.NoRow, ownership.Absent, ownership.TokenProof)}
	w.set(workerPool(3))
	w.p.first = func(path string, body map[string]any) {
		maps.Copy(body, earlier)
		w.p.must(http.MethodPost, path, body)
		w.found = w.liveUID()
	}
	w.p.lose = unclearAnswers(t, namedCluster())[answer]
	return w
}

func overtakingAnswers(t *testing.T) []string {
	return append(slices.Sorted(maps.Keys(unclearAnswers(t, namedCluster()))), conflictAnswer)
}

func eachOvertakingAnswer(t *testing.T, run func(t *testing.T, answer string)) {
	t.Helper()
	for _, answer := range overtakingAnswers(t) {
		t.Run(answer, func(t *testing.T) {
			t.Parallel()
			run(t, answer)
		})
	}
}

// workers is how many nodes the platform has in the worker pool.
func (w *ownedWorld) workers() int {
	w.t.Helper()
	nodePools, isList := w.p.must(http.MethodGet, w.path(), nil)["nodePools"].([]any)
	if !isList {
		w.t.Fatal("the cluster has no node pools")
	}
	for _, v := range nodePools {
		if pool, ok := v.(map[string]any); ok && pool["id"] == "gpu-workers" {
			if count, ok := pool["nodeCount"].(float64); ok {
				return int(count)
			}
		}
	}
	w.t.Fatalf("no worker pool in %v", nodePools)
	return 0
}

func TestAClusterOfAnEarlierRunGetsTheOpenChanges(t *testing.T) {
	t.Parallel()
	eachOvertakingAnswer(t, func(t *testing.T, answer string) {
		w := overtaken(t, answer, map[string]any{"nodePools": []any{map[string]any{"id": "gpu-workers", "nodeCount": 2}}})
		w.applies()
		w.keeps(w.found)
		if got := w.sent(); got != "create, scale" {
			t.Errorf("sent %q, want the refused create and one scale", got)
		}
		if got := w.workers(); got != 3 {
			t.Errorf("the platform has %d workers, want 3", got)
		}
		w.settled()
	})
}

func TestAClusterOfAnEarlierRunKeepsItsType(t *testing.T) {
	t.Parallel()
	eachOvertakingAnswer(t, func(t *testing.T, answer string) {
		w := overtaken(t, answer, map[string]any{
			"clusterType": ownedRegionPath + "/compute/cluster-types/gpu-inference", "nodePools": []any{},
		})
		done := w.apply()
		w.endsWithoutARow(done)
		containsAll(t, "the refusal", strings.Join(done.applyErrs, "\n"), "different ClusterType")
	})
}

// endsWithoutARow checks that the apply failed, the cluster still exists, and
// state contains no row for it.
func (w *foundCreate) endsWithoutARow(done coreRun) {
	w.t.Helper()
	if len(done.planErrs) > 0 || len(done.applyErrs) == 0 || done.row != nil {
		w.t.Fatalf("want an error of the apply and no row, got row=%v plan=%q apply=%q", done.row, done.planErrs, done.applyErrs)
	}
	if got := w.sent(); got != "create" {
		w.t.Errorf("sent %q, want only the create", got)
	}
	w.keeps(w.found)
}

// runsOut applies while the cluster doesn't settle, until the wait ends. Then it
// lets the cluster finish, and runs the same configuration again.
func (w *foundCreate) runsOut() {
	w.t.Helper()
	w.createsWithin("15s") // Allow time to find the cluster before timeout.
	done := w.apply()
	if w.found == "" {
		w.found = w.liveUID()
	}
	w.endsWithoutARow(done)
	containsAll(w.t, "the error", strings.Join(done.applyErrs, "\n"), "Apply again with the same create token")

	w.p.must(http.MethodPatch, w.path(), map[string]any{"displayName": ""})
	w.set(map[string]any{nameTimeouts: nil})
	w.p.forget()
	w.applies()
	w.keeps(w.found)
	if got := w.sent(); got != "" {
		w.t.Errorf("the next apply sent %q, want nothing", got)
	}
	w.settled()
}

// TestAWaitForAFoundClusterThatRunsOutSavesNoRow checks that a timeout leaves
// no row. Terraform would taint a row returned with a create error and could
// delete the cluster on the next apply.
func TestAWaitForAFoundClusterThatRunsOutSavesNoRow(t *testing.T) {
	t.Parallel()
	t.Run("an earlier run's", func(t *testing.T) {
		t.Parallel()
		eachOvertakingAnswer(t, func(t *testing.T, answer string) {
			overtaken(t, answer, map[string]any{"displayName": markNeverSettles}).runsOut()
		})
	})
	t.Run("this run's", func(t *testing.T) {
		t.Parallel()
		for answer, lose := range unclearAnswers(t, namedCluster()) {
			t.Run(answer, func(t *testing.T) {
				t.Parallel()
				w := &foundCreate{ownedWorld: start(t, ownership.Cluster, ownership.NoRow, ownership.Absent, ownership.TokenProof)}
				w.p.marker, w.p.lose = markNeverSettles, lose
				w.runsOut()
			})
		}
	})
}

// A takeover can be interrupted in any of its reads, the last one included.
func TestAnInterruptedTakeoverSaysToApplyAgain(t *testing.T) {
	t.Parallel()
	w := start(t, ownership.Cluster, ownership.NoRow, ownership.Ready, ownership.TokenProof)
	uid := w.uid
	const most = 50 // More reads than a takeover makes.
	// The first read is the one that finds the cluster.
	for last := int32(2); last < most; last++ {
		p := w.core().start()
		null := tftypes.NewValue(p.obj, nil)
		planned := p.plan(null, nil)
		ctx, stop := context.WithCancel(t.Context())
		var reads atomic.Int32
		w.p.gate = func(string) {
			if reads.Add(1) == last {
				stop()
			}
		}
		done := p.apply(ctx, null, planned)
		stop()
		w.p.openGate()
		w.keeps(uid)
		if got := w.sent(); got != "" {
			t.Fatalf("stopped at read %d, the takeover sent %q", last, got)
		}
		errs := diagnosticErrors(done.diags)
		if len(errs) == 0 {
			if last < 4 || w.boundTo(&coreRow{value: done.state}) != uid {
				t.Fatalf("the takeover finished with read %d and row %v", last, done.state)
			}
			return
		}
		if !done.state.IsNull() {
			t.Errorf("stopped at read %d, the takeover left a row", last)
		}
		containsAll(t, "the error", strings.Join(errs, "\n"), "pply again with the same")
	}
	t.Fatalf("the takeover never finished in %d reads", most)
}

// TestTheOldRowsDeleteLeavesAClusterFoundLate checks that another row's delete
// preserves a cluster whose UID became known only during polling
// after a 504 response.
func TestTheOldRowsDeleteLeavesAClusterFoundLate(t *testing.T) {
	t.Parallel()
	w := start(t, ownership.Cluster, ownership.NoRow, ownership.Absent, ownership.TokenProof)
	named := unclearAnswers(t, namedCluster())[namedTimeout]
	w.p.lose = func(answer http.ResponseWriter) {
		var reads atomic.Int32
		w.p.hide = func(path string) bool { return path == w.path() && reads.Add(1) == 1 }
		named(answer)
	}
	p := w.core().start()
	null := tftypes.NewValue(p.obj, nil)
	done := p.apply(t.Context(), null, p.plan(null, nil))
	if errs := diagnosticErrors(done.diags); len(errs) > 0 {
		t.Fatalf("the create failed: %q", errs)
	}
	w.p.hide = nil
	twoRows{
		w: w, uid: w.liveUID(), took: p,
		old: &coreRow{value: done.state}, now: &coreRow{value: done.state, private: done.private},
	}.leavesAfterCreate(p.destroy(done.state, nil))
}
