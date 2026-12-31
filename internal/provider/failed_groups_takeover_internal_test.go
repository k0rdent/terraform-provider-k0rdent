package provider

import (
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

// The platform can accept a security group change and report `active` even if
// cluster creation never finished. The reported state alone can't distinguish
// failed creation from a failed group change on a previously healthy cluster.
// During takeover, no prior row identifies the failed change.

const groupFailsOnce = "fake-render-fails-once"

// groupsStopATakeover runs an apply in which the platform accepts a group
// change but fails to apply it. The cluster remains failed and the
// provider saves no row.
func groupsStopATakeover(t *testing.T, proof ownership.Proof, cli string) *ownedWorld {
	t.Helper()
	w := start(t, ownership.Cluster, ownership.NoRow, ownership.Ready, proof)
	w.cli = cli
	w.securityGroup(groupFailsOnce)
	w.set(map[string]any{nameSecurityGroups: []any{groupFailsOnce}})
	done := w.step()
	if len(done.applyErrs) == 0 || done.row != nil || w.sent() != "update" || w.liveState() != failedState {
		t.Fatalf("setup: the takeover sent %q, left the row %+v and a cluster that's %q: %q %q",
			w.sent(), done.row, w.liveState(), done.planErrs, done.applyErrs)
	}
	w.keeps(w.uid)
	return w
}

// groupsFailOnAFailedCreate is a cluster that was never built, and whose group
// change failed after its create.
func groupsFailOnAFailedCreate(t *testing.T, cli string) *ownedWorld {
	t.Helper()
	w := start(t, ownership.Cluster, ownership.NoRow, ownership.FailedCreate, ownership.TokenProof)
	w.cli = cli
	w.securityGroup(groupFailsOnce)
	w.p.must(http.MethodPatch, w.path(), map[string]any{fieldSecurityGroups: []any{groupFailsOnce}})
	w.p.await(w.path(), failedState)
	op, ok := w.p.must(http.MethodGet, w.path()+"?includeStages=true", nil)["operation"].(map[string]any)
	if !ok || op["stages"] != nil {
		t.Fatalf("setup: the platform still shows what failed: %v", op)
	}
	w.set(map[string]any{nameSecurityGroups: []any{groupFailsOnce}})
	return w
}

func (w *ownedWorld) heldGroups() []any {
	w.t.Helper()
	groups, isList := w.p.must(http.MethodGet, w.path(), nil)[fieldSecurityGroups].([]any)
	if !isList {
		w.t.Fatalf("%s has no list of security groups", w.path())
	}
	return groups
}

// asksForKeep holds the expected recovery advice when the provider can't
// identify the failed operation.
var asksForKeep = []string{"has failed", "No state was recorded, and nothing was changed or deleted", "`on_failed = \"keep\"`"}

// refusesTheFailedCluster runs apply twice and checks that each attempt fails,
// sends no writes, saves no row, and reports the same failure as the plan.
func (w *ownedWorld) refusesTheFailedCluster(wants ...string) {
	w.t.Helper()
	held := w.heldGroups()
	for range 2 {
		done := w.step()
		if len(done.planErrs) > 0 || len(done.applyErrs) == 0 || done.row != nil || w.sent() != "" {
			w.t.Fatalf("want an apply that fails, sends nothing and saves no row, sent %q and left %+v: %q %q",
				w.sent(), done.row, done.planErrs, done.applyErrs)
		}
		w.keeps(w.uid)
		if state := w.liveState(); state != failedState || !slices.Equal(w.heldGroups(), held) {
			w.t.Fatalf("the cluster is %q with the groups %v, want it as it was", state, w.heldGroups())
		}
		warned := strings.Join(done.planWarns, "\n")
		containsAll(w.t, "the plan", warned, "has failed", "apply sends it nothing and fails")
		if strings.Contains(warned, nameSecurityGroups) {
			w.t.Errorf("the plan promises something about the groups: %s", warned)
		}
		containsAll(w.t, "the error", strings.Join(done.applyErrs, "\n"), wants...)
	}
}

// recordsAsItIs begins recovery by setting `on_failed = "keep"` without
// changing the rest of the configuration.
func recordsAsItIs(w *ownedWorld) {
	w.t.Helper()
	w.set(map[string]any{onFailedAttribute: failedKept})
	if done := w.step(); done.failed() || w.sent() != "" {
		w.t.Fatalf("the apply with `keep` sent %q: %q %q", w.sent(), done.planErrs, done.applyErrs)
	}
	w.keeps(w.uid)
	if w.row == nil || w.row.tainted || w.boundTo(w.row) != w.uid || rowText(w.t, w.row, nameState) != failedState {
		w.t.Fatalf("the failed cluster isn't in state as it is: %+v", w.row)
	}
}

func replacesOnRequest(w *ownedWorld) {
	w.t.Helper()
	recordsAsItIs(w)
	w.set(map[string]any{"allow_replace": true})
	w.replace = true
	done := w.step()
	w.replace = false
	if done.failed() || w.sent() != "delete, create" || w.liveUID() == w.uid || w.liveState() != settledState {
		w.t.Fatalf("the replacement sent %q and left a cluster that's %q: %q %q",
			w.sent(), w.liveState(), done.planErrs, done.applyErrs)
	}
	w.set(map[string]any{"allow_replace": nil})
	if done = w.step(); done.failed() || w.sent() != "" {
		w.t.Fatalf("the apply without `allow_replace` sent %q: %q %q", w.sent(), done.planErrs, done.applyErrs)
	}
	w.hasNothingToDo()
}

func destroysTheRow(w *ownedWorld) {
	w.t.Helper()
	recordsAsItIs(w)
	w.p.forget()
	done := w.destroyNow()
	if done.failed() || done.row != nil || w.sent() != "delete" || w.liveUID() != "" {
		w.t.Fatalf("destroy sent %q: %q %q", w.sent(), done.planErrs, done.applyErrs)
	}
}

func (w *ownedWorld) destroyNow() coreRun {
	w.t.Helper()
	if w.cli == "" {
		return w.core().destroy(w.t.Context(), w.row)
	}
	return w.onTheCLI().destroyNow(w.t.Context(), w.row)
}

// repairsItByHand sends the request that the error names, which is right if a
// group change is what failed. The next plain apply takes the cluster over.
func repairsItByHand(w *ownedWorld) {
	w.t.Helper()
	w.p.must(http.MethodPatch, w.path(), map[string]any{fieldSecurityGroups: w.heldGroups()})
	w.p.await(w.path(), settledState)
	if done := w.step(); done.failed() || w.sent() != "" {
		w.t.Fatalf("the takeover sent %q: %q %q", w.sent(), done.planErrs, done.applyErrs)
	}
	w.keeps(w.uid)
	w.hasNothingToDo()
}

func eachFailedGroupChange(t *testing.T, cli string) {
	t.Helper()
	failures := map[string]func(t *testing.T) *ownedWorld{
		"groups of a takeover, by token": func(t *testing.T) *ownedWorld {
			t.Helper()
			return groupsStopATakeover(t, ownership.TokenProof, cli)
		},
		"groups of a takeover, by UID": func(t *testing.T) *ownedWorld {
			t.Helper()
			return groupsStopATakeover(t, ownership.UIDProof, cli)
		},
		"never built": func(t *testing.T) *ownedWorld {
			t.Helper()
			return groupsFailOnAFailedCreate(t, cli)
		},
		"never built, other groups": func(t *testing.T) *ownedWorld {
			t.Helper()
			w := groupsFailOnAFailedCreate(t, cli)
			w.securityGroup("guard")
			w.set(map[string]any{nameSecurityGroups: []any{"guard"}})
			return w
		},
	}
	for failure, fails := range failures {
		for wayOut, takes := range map[string]func(*ownedWorld){
			"replaced": replacesOnRequest, "destroyed": destroysTheRow, "groups sent by hand": repairsItByHand,
		} {
			if strings.HasPrefix(failure, "never built") && wayOut == "groups sent by hand" {
				continue // The error says not to.
			}
			t.Run(failure+"/"+wayOut, func(t *testing.T) {
				t.Parallel()
				w := fails(t)
				w.refusesTheFailedCluster(append([]string{
					"PATCH " + w.path(), `{"securityGroups": ["` + groupFailsOnce + `"]}`, "Don't send it if something else failed",
				}, asksForKeep...)...)
				takes(w)
			})
		}
	}
}

func TestATakeoverSendsNoGroupsAfterAFailedGroupChange(t *testing.T) {
	t.Parallel()
	eachFailedGroupChange(t, "")
}

func TestAccOwnership_FailedGroupChange(t *testing.T) {
	cli, _ := onEachCLI(t)
	eachFailedGroupChange(t, cli)
}

// editOperation changes what reads show of the cluster and its last operation.
func (w *ownedWorld) editOperation(edit func(cluster, operation map[string]any)) {
	w.p.showAs(w.uid, func(o map[string]any) {
		if op, ok := o["operation"].(map[string]any); ok {
			edit(o, op)
		}
	})
}

// Whatever the platform shows of a failure that isn't the create's, a takeover
// sends no groups.
func TestATakeoverSendsGroupsToNoOtherFailure(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		live  ownership.Live
		alter func(w *ownedWorld)
		wants []string // asksForKeep, if nil
	}{
		"the configuration leaves the groups out": {
			live:  ownership.FailedLater,
			alter: func(w *ownedWorld) { w.set(map[string]any{nameSecurityGroups: nil}) },
		},
		"a create whose stages and start are gone": {
			live: ownership.FailedCreate,
			alter: func(w *ownedWorld) {
				w.dropStages()
				w.editOperation(func(_, op map[string]any) { delete(op, "startedAt") })
			},
		},
		"an upgrade failed": {
			live: ownership.FailedLater,
			alter: func(w *ownedWorld) {
				w.editOperation(func(_, op map[string]any) {
					op["stages"] = []any{map[string]any{"key": k0rdent.ClusterRuntimeEventStageUpdatingCluster, "status": "failed"}}
				})
			},
		},
		"another ClusterType": {
			live: ownership.FailedLater,
			alter: func(w *ownedWorld) {
				w.set(map[string]any{nameClusterType: ownedRegionPath + "/compute/cluster-types/gpu-inference"})
			},
			wants: []string{"different ClusterType"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := start(t, ownership.Cluster, ownership.NoRow, tc.live, ownership.TokenProof)
			w.securityGroup("guard")
			w.set(map[string]any{nameSecurityGroups: []any{"guard"}})
			tc.alter(w)
			if tc.wants == nil {
				tc.wants = asksForKeep
			}
			w.refusesTheFailedCluster(tc.wants...)
		})
	}
}

// TestATakeoverSendsGroupsOnlyToAReadyCluster simulates failure between
// takeover reads. The provider may send the group change only if the last read
// before the write showed a ready cluster.
func TestATakeoverSendsGroupsOnlyToAReadyCluster(t *testing.T) {
	t.Parallel()
	for until := int32(1); ; until++ {
		w := start(t, ownership.Cluster, ownership.NoRow, ownership.Ready, ownership.TokenProof)
		w.securityGroup("guard")
		w.set(map[string]any{nameSecurityGroups: []any{"guard"}})
		var reads, before atomic.Int32
		w.p.gate = func(path string) {
			if path == w.path() {
				reads.Add(1)
			}
		}
		w.p.showAs(w.uid, func(o map[string]any) {
			if reads.Load() > until {
				o["state"], o["stateReason"], o["stateMessage"] = failedState, "INTERNAL", "the platform lost it"
			}
		})
		w.p.updated = func(map[string]any) { before.CompareAndSwap(0, reads.Load()) }
		done := w.step()
		w.keeps(w.uid)
		if w.sent() == "" {
			if len(done.applyErrs) == 0 || reads.Load() <= until {
				t.Fatalf("the cluster failed after read %d of %d, and the apply sent nothing: %q", until, reads.Load(), done.applyErrs)
			}
			continue
		}
		if before.Load() > until {
			t.Errorf("the cluster failed after read %d, and read %d came before the groups went out", until, before.Load())
		}
		return
	}
}

// eachTakeoverWithoutGroups checks that omitting `security_groups` preserves a
// healthy cluster's groups regardless of how the provider verified ownership.
func eachTakeoverWithoutGroups(t *testing.T, cli string) {
	t.Helper()
	for _, proof := range []ownership.Proof{ownership.TokenProof, ownership.UIDProof, ownership.UIDLostToken} {
		t.Run(string(proof), func(t *testing.T) {
			t.Parallel()
			w := start(t, ownership.Cluster, ownership.NoRow, ownership.Ready, proof)
			w.cli = cli
			w.securityGroup("guard")
			w.p.must(http.MethodPatch, w.path(), map[string]any{fieldSecurityGroups: []any{"guard"}})
			w.p.await(w.path(), settledState)
			if done := w.step(); done.failed() || w.p.patched[fieldSecurityGroups] != nil {
				t.Fatalf("the takeover sent %q, the last with %v: %q %q", w.sent(), w.p.patched, done.planErrs, done.applyErrs)
			}
			w.keeps(w.uid)
			if got := w.heldGroups(); !slices.Equal(got, []any{"guard"}) {
				t.Fatalf("the takeover left the groups %v", got)
			}
			w.hasNothingToDo()
		})
	}
}

func TestATakeoverKeepsGroupsThatAreLeftOut(t *testing.T) {
	t.Parallel()
	eachTakeoverWithoutGroups(t, "")
}

func TestAccOwnership_ATakeoverKeepsGroupsThatAreLeftOut(t *testing.T) {
	cli, _ := onEachCLI(t)
	eachTakeoverWithoutGroups(t, cli)
}
