package provider

import (
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

// The platform may still recover the cluster during the window after a failed
// create. A takeover that ends in that window saves no row because Terraform
// would taint it and the next apply could delete a recovered cluster.

// failingClusters are the two ways a takeover learns that a create failed.
func failingClusters(cli string) map[string]func(t *testing.T) *ownedWorld {
	begin := func(t *testing.T, live ownership.Live) *ownedWorld {
		t.Helper()
		w := start(t, ownership.Cluster, ownership.NoRow, live, ownership.TokenProof)
		w.cli, w.window = cli, time.Hour
		w.createsWithin("15s") // Allow time to observe failure before timeout.
		return w
	}
	return map[string]func(t *testing.T) *ownedWorld{
		"it had failed before": func(t *testing.T) *ownedWorld {
			t.Helper()
			return begin(t, ownership.FailedCreate)
		},
		"it fails during the takeover": func(t *testing.T) *ownedWorld {
			t.Helper()
			w := begin(t, ownership.Creating)
			w.failsWhileApplying()
			return w
		},
	}
}

// failsWhileApplying shows the cluster `creating` until an apply has read it a
// few times, and `failed` in the same execution from then on.
func (w *ownedWorld) failsWhileApplying() {
	var reads atomic.Int32
	w.p.gate = func(path string) {
		if path == w.path() && w.applying {
			reads.Add(1)
		}
	}
	w.p.showAs(w.uid, func(o map[string]any) {
		if o["state"] == stateDeleting {
			return
		}
		op, ok := o["operation"].(map[string]any)
		if !ok {
			w.t.Error("the cluster shows no operation")
			return
		}
		op["stages"] = []any{map[string]any{"key": k0rdent.ClusterRuntimeEventStageDeployingCluster, "status": "pending"}}
		o["state"], op["status"], op["executionId"] = creatingState, "running", "of-the-create"
		const untilItFails = 5
		if reads.Load() > untilItFails {
			o["state"], o["stateReason"], o["stateMessage"] = failedState, "INTERNAL", "no hosts answered"
			op["status"], op["completedAt"] = "failed", time.Now().UTC().Format(time.RFC3339)
		}
	})
}

func (w *ownedWorld) createsWithin(limit string) {
	w.set(map[string]any{nameTimeouts: map[string]any{"create": limit}})
}

// endsWithoutARow runs apply once during the recovery window.
func (w *ownedWorld) endsWithoutARow() {
	w.t.Helper()
	done := w.step()
	if len(done.planErrs) > 0 || len(done.applyErrs) == 0 || w.sent() != "" {
		w.t.Fatalf("want an apply that fails and sends nothing, sent %q: %q %q", w.sent(), done.planErrs, done.applyErrs)
	}
	if done.row != nil {
		w.t.Fatalf("the takeover left a row, tainted %t, for a cluster that can still come back", done.row.tainted)
	}
	w.keeps(w.uid)
	containsAll(w.t, "the error", strings.Join(done.applyErrs, "\n"),
		"Could not finish taking over the cluster", "`failed`", "can still bring it back", "No state was recorded", "Apply again")
}

func eachFailingTakeover(t *testing.T, cli string) {
	t.Helper()
	for name, begin := range failingClusters(cli) {
		t.Run(name+"/it comes back", func(t *testing.T) {
			t.Parallel()
			w := begin(t)
			w.endsWithoutARow()
			w.comesBack()
			w.createsWithin("2m")
			if done := w.step(); done.failed() || w.sent() != "" {
				t.Fatalf("the next apply sent %q: %q %q", w.sent(), done.planErrs, done.applyErrs)
			}
			w.keeps(w.uid)
			w.hasNothingToDo()
		})
		t.Run(name+"/it stays failed", func(t *testing.T) {
			t.Parallel()
			w := begin(t)
			w.endsWithoutARow()
			w.endsWithoutARow()
			w.window = time.Nanosecond
			w.createsWithin("2m")
			done := w.step()
			if len(done.applyErrs) == 0 || w.sent() != "" || done.row == nil || !done.row.tainted {
				t.Fatalf("want the final failure in state for the next plan to replace, sent %q and left %+v: %q %q",
					w.sent(), done.row, done.planErrs, done.applyErrs)
			}
			failed := w.uid
			if done = w.step(); done.failed() || w.sent() != "delete, create" || w.liveUID() == failed {
				t.Fatalf("the next apply sent %q: %q %q", w.sent(), done.planErrs, done.applyErrs)
			}
			w.hasNothingToDo()
		})
	}
}

func TestATakeoverOfAFailingClusterSavesNoRow(t *testing.T) {
	t.Parallel()
	eachFailingTakeover(t, "")
}

func TestAccOwnership_FailingTakeover(t *testing.T) {
	cli, _ := onEachCLI(t)
	eachFailingTakeover(t, cli)
}
