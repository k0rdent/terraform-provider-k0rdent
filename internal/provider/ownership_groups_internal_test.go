package provider

import (
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/fake"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

// These tests cover stalled operations and duplicate creation. Each case must
// either finish on the next plain apply with no changes on a subsequent apply,
// or remove all objects during teardown.

// start is a cell of the table a sequence starts from.
func start(t *testing.T, kind string, row ownership.Row, live ownership.Live, proof ownership.Proof) *ownedWorld {
	t.Helper()
	return startAt(t, kind, row, live, proof, 1)
}

func startAt(t *testing.T, kind string, row ownership.Row, live ownership.Live, proof ownership.Proof, n int) *ownedWorld {
	t.Helper()
	api, err := fake.New(fake.Options{TokenLifetime: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	at := slices.IndexFunc(ownership.Kinds(), func(k ownership.Kind) bool { return k.Name == kind })
	cell := ownership.Cell{Kind: ownership.Kinds()[at], Row: row, Live: live, Proof: proof, Command: ownership.Apply}
	if why := cell.Impossible(); why != "" {
		t.Fatalf("%s can't happen: %s", cell.Name(), why)
	}
	w := newOwnedWorld(t, cell, n, api)
	w.seed()
	return w
}

func (w *ownedWorld) set(more map[string]any) {
	w.config = maps.Clone(w.config)
	maps.Copy(w.config, more)
}

func (w *ownedWorld) apply() coreRun {
	w.t.Helper()
	done := w.core().apply(w.t.Context(), w.row)
	w.row = done.row
	return done
}

func (w *ownedWorld) applies() {
	w.t.Helper()
	if done := w.apply(); done.failed() {
		w.t.Fatalf("apply failed: %q %q", done.planErrs, done.applyErrs)
	}
}

// settled checks that the row holds the live object and that one more apply
// has nothing to do.
func (w *ownedWorld) settled() {
	w.t.Helper()
	if w.row == nil || w.row.tainted || w.boundTo(w.row) != w.liveUID() {
		w.t.Fatalf("the row isn't bound to the live object: %+v", w.row)
	}
	w.p.forget()
	done := w.apply()
	if done.failed() || done.action != coreNoOp {
		w.t.Fatalf("one more apply plans %q: %q %q", done.action, done.planErrs, done.applyErrs)
	}
	if got := w.sent(); got != "" {
		w.t.Fatalf("one more apply sent %q", got)
	}
}

// keeps checks that the commands so far left the object that was there.
func (w *ownedWorld) keeps(uid string) {
	w.t.Helper()
	if got := w.liveUID(); got != uid {
		w.t.Fatalf("the platform has %q, want the object from before, %q", got, uid)
	}
}

// tearsDown tests cleanup after possible state loss. It runs an `adopt_only`
// apply that sends no writes, then runs destroy.
func (w *ownedWorld) tearsDown() {
	w.t.Helper()
	w.set(map[string]any{adoptOnlyAttribute: true})
	w.p.forget()
	w.applies()
	if got := w.sent(); got != "" {
		w.t.Fatalf("the `adopt_only` apply sent %q", got)
	}
	done := w.core().destroy(w.t.Context(), w.row)
	if done.failed() || done.row != nil {
		w.t.Fatalf("destroy failed: %q %q", done.planErrs, done.applyErrs)
	}
	if uid := w.liveUID(); uid != "" {
		w.t.Fatalf("the teardown left %s behind", uid)
	}
}

// A replacement was stopped after the platform took the new cluster and before
// Terraform saved it, so state still holds the old one.
func TestOwnershipGroup_StoppedReplacement(t *testing.T) {
	t.Parallel()
	for _, row := range []ownership.Row{ownership.UnfinishedRow, ownership.TaintedRow} {
		t.Run("retry over an "+string(row), func(t *testing.T) {
			t.Parallel()
			w := start(t, ownership.Cluster, row, ownership.Another, ownership.TokenProof)
			uid := w.uid
			w.applies()
			w.keeps(uid)
			w.settled()
		})
		t.Run("teardown over an "+string(row), func(t *testing.T) {
			t.Parallel()
			start(t, ownership.Cluster, row, ownership.Another, ownership.TokenProof).tearsDown()
		})
	}
}

func TestOwnershipGroup_FailedCluster(t *testing.T) {
	t.Parallel()
	for _, row := range []ownership.Row{ownership.UnfinishedRow, ownership.NoRow} {
		t.Run("retry over "+string(row), func(t *testing.T) {
			t.Parallel()
			w := start(t, ownership.Cluster, row, ownership.FailedCreate, ownership.TokenProof)
			uid := w.uid
			if row == ownership.NoRow {
				// This apply fails and records the cluster, which the next one replaces.
				if done := w.apply(); !done.failed() {
					t.Fatal("an apply over a failed cluster succeeded")
				}
				w.keeps(uid)
			}
			w.applies()
			if w.liveUID() == uid {
				t.Fatal("the failed cluster is still there")
			}
			w.settled()
		})
	}
	t.Run("kept", func(t *testing.T) {
		t.Parallel()
		w := start(t, ownership.Cluster, ownership.UnfinishedRow, ownership.FailedCreate, ownership.TokenProof)
		uid := w.uid
		w.set(map[string]any{onFailedAttribute: failedKept})
		w.applies()
		w.keeps(uid)
	})
	for _, row := range []ownership.Row{ownership.UnfinishedRow, ownership.NoRow} {
		t.Run("teardown over "+string(row), func(t *testing.T) {
			t.Parallel()
			start(t, ownership.Cluster, row, ownership.FailedCreate, ownership.TokenProof).tearsDown()
		})
	}
}

// State was lost before a change was finished, so the cluster has the old
// value and the configuration the new one.
func TestOwnershipGroup_LostStateWithAnOpenChange(t *testing.T) {
	t.Parallel()
	pool := func(set map[string]any) map[string]any {
		return map[string]any{"node_pool": map[string]any{"gpu-workers": set}}
	}
	for name, change := range map[string]map[string]any{
		"size":    pool(map[string]any{"node_count": 2}),
		"labels":  pool(map[string]any{"node_count": 1, "labels": map[string]any{"team": "blue"}}),
		"version": {"cluster_type": ownedRegionPath + "/compute/cluster-types/gpu-training/versions/33333333-3333-3333-3333-333333333333"},
		"tags":    {"tags": map[string]any{"team": "blue"}},
		"groups":  {"security_groups": []any{"guard"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := start(t, ownership.Cluster, ownership.NoRow, ownership.Absent, ownership.TokenProof)
			w.p.must(http.MethodPost, w.scope()+"/networking/security-groups", map[string]any{
				"id": "guard", "rules": map[string]any{"ingress": []any{}, "egress": []any{}},
			})
			w.p.await(w.scope()+"/networking/security-groups/guard", settledState)
			w.set(pool(map[string]any{"node_count": 1}))
			w.set(map[string]any{"cluster_type": ownedRegionPath + "/compute/cluster-types/gpu-training/versions/22222222-2222-2222-2222-222222222222"})
			w.applies()
			uid := w.liveUID()
			w.row = nil
			w.set(change)
			w.p.forget()
			w.applies()
			w.keeps(uid)
			if w.sent() == "" {
				t.Fatal("the takeover didn't send the change")
			}
			w.settled()
		})
	}
}

// The configuration has a new token that never reached the platform.
func TestOwnershipGroup_UnsentToken(t *testing.T) {
	t.Parallel()
	t.Run("the row has the cluster", func(t *testing.T) {
		t.Parallel()
		start(t, ownership.Cluster, ownership.ReadyRow, ownership.Ready, ownership.OtherToken).tearsDown()
	})
	t.Run("the state is lost", func(t *testing.T) {
		t.Parallel()
		w := start(t, ownership.Cluster, ownership.NoRow, ownership.Ready, ownership.OtherToken)
		uid := w.uid
		done := w.apply()
		if len(done.planErrs) > 0 || done.row != nil {
			t.Errorf("want a refusal of the apply and no row, got %q and %+v", done.planErrs, done.row)
		}
		containsAll(t, "the refusal", strings.Join(done.applyErrs, "\n"), "Set `create_token` back")
		if got := w.sent(); got != "" {
			t.Errorf("sent %q for a cluster with another token", got)
		}
		w.keeps(uid)
		w.set(map[string]any{createTokenAttribute: foreignToken})
		w.tearsDown()
	})
}

// TestOwnershipGroup_BindingOnAnotherVPC checks that the provider reports when
// the configured name refers to a different VPC.
func TestOwnershipGroup_BindingOnAnotherVPC(t *testing.T) {
	t.Parallel()
	t.Run("before the plan", func(t *testing.T) {
		t.Parallel()
		w := start(t, ownership.VPCSecurityGroups, ownership.ReadyRow, ownership.Another, ownership.NoProof)
		before := w.boundTo(w.row)
		done := w.apply()
		if done.failed() {
			t.Fatalf("apply failed: %q %q", done.planErrs, done.applyErrs)
		}
		containsAll(t, "the plan", strings.Join(done.planWarns, "\n"), before, w.uid, othersGroup)
		w.settled()
	})
	for _, row := range []ownership.Row{ownership.NoRow, ownership.ReadyRow} {
		t.Run("after the plan with "+string(row), func(t *testing.T) {
			t.Parallel()
			w := start(t, ownership.VPCSecurityGroups, row, ownership.Ready, ownership.NoProof)
			w.set(map[string]any{nameSecurityGroups: []any{"guard", othersGroup}})
			w.between = func() { w.replaceVPC(); w.p.forget() }
			done := w.apply()
			w.between = nil
			if len(done.planErrs) > 0 || len(done.applyErrs) == 0 {
				t.Errorf("want an error of the apply, got %q %q", done.planErrs, done.applyErrs)
			}
			if got := w.sent(); got != "" {
				t.Errorf("sent %q to a VPC that no plan showed", got)
			}
		})
	}
}

func TestOwnershipGroup_TeardownAfterALostState(t *testing.T) {
	t.Parallel()
	for _, live := range []ownership.Live{ownership.Creating, ownership.Ready, ownership.Deleting, ownership.Absent} {
		t.Run(string(live), func(t *testing.T) {
			t.Parallel()
			start(t, ownership.Cluster, ownership.NoRow, live, ownership.TokenProof).tearsDown()
		})
	}
}

// each runs a sequence for some kinds.
func each(t *testing.T, kinds []string, run func(t *testing.T, kind string)) {
	t.Helper()
	for _, kind := range kinds {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			run(t, kind)
		})
	}
}

var unnamedKinds = []string{
	ownership.FileStore, ownership.Network, ownership.Subnet, ownership.SecurityGroup, ownership.VPCPeering, ownership.Project,
}

// TestOwnershipGroup_SecondObject creates objects without a name. The row holds
// the one that was made. After a lost state nothing finds it, so the next apply
// makes another one and leaves the first alone.
func TestOwnershipGroup_SecondObject(t *testing.T) {
	t.Parallel()
	each(t, unnamedKinds, func(t *testing.T, kind string) {
		w := start(t, kind, ownership.NoRow, ownership.Absent, ownership.Unnamed)
		create := func() (id, uid string) {
			t.Helper()
			w.p.forget()
			w.row = nil
			done := w.apply()
			if done.failed() || done.row == nil || w.sent() != "create" {
				t.Fatalf("want one create and a row, sent %q: %q %q", w.sent(), done.planErrs, done.applyErrs)
			}
			w.at = rowText(t, done.row, "id")
			return w.at, w.liveUID()
		}
		first, uid := create()
		w.p.forget()
		if w.applies(); w.sent() != "" {
			t.Errorf("the next apply sent %q", w.sent())
		}
		if second, other := create(); second == first || other == uid || other == "" {
			t.Errorf("made %q with the UID %q after %q with %q", second, other, first, uid)
		}
		if w.at = first; w.liveUID() != uid {
			t.Errorf("the first object now has the UID %q, want %q", w.liveUID(), uid)
		}
	})
}

// TestOwnershipGroup_FirstReleaseLeftover simulates v0.1.0 creating an object
// with a random name and losing its state.
func TestOwnershipGroup_FirstReleaseLeftover(t *testing.T) {
	t.Parallel()
	each(t, unnamedKinds, func(t *testing.T, kind string) {
		w := start(t, kind, ownership.NoRow, ownership.Leftover, ownership.NoProof)
		leftover, uid := w.at, w.uid
		done := w.apply()
		line := fmt.Sprintf("adopt_uid = %q", uid)
		for when, said := range map[string][]string{"plan": done.planWarns, "apply": slices.Concat(done.applyWarn, done.applyErrs)} {
			if text := strings.Join(said, "\n"); !strings.Contains(text, line) || !strings.Contains(text, leftover) {
				t.Errorf("the %s doesn't name %s with %s: %q", when, leftover, line, said)
			}
		}
		// Both lines from the message take the leftover over.
		w = start(t, kind, ownership.NoRow, ownership.Leftover, ownership.NoProof)
		w.set(map[string]any{"id": w.at, adoptUIDAttribute: w.uid})
		w.applies()
		if got := w.sent(); got != "" {
			t.Errorf("the takeover sent %q", got)
		}
		w.settled()
	})
}

// The state was lost, and the configuration can prove the object.
func TestOwnershipGroup_EmptyState(t *testing.T) {
	t.Parallel()
	proof := map[string]ownership.Proof{
		ownership.Subnet: ownership.TokenProof, ownership.VPCPeering: ownership.TokenProof,
		ownership.FileStore: ownership.DerivedProof, ownership.Project: ownership.DerivedProof,
	}
	each(t, slices.Sorted(maps.Keys(proof)), func(t *testing.T, kind string) {
		w := start(t, kind, ownership.NoRow, ownership.Ready, proof[kind])
		uid := w.uid
		w.applies()
		w.keeps(uid)
		if got := w.sent(); got != "" {
			t.Errorf("the takeover sent %q", got)
		}
		w.settled()
	})
}

// TestOwnershipGroup_AdoptUID checks that the error includes the object's
// `adopt_uid` assignment when the configuration can't establish ownership. A
// webhook has no name that could be taken, so its create goes ahead.
func TestOwnershipGroup_AdoptUID(t *testing.T) {
	t.Parallel()
	kinds := append([]string{ownership.InstanceGroup, ownership.Cluster}, unnamedKinds...)
	each(t, kinds, func(t *testing.T, kind string) {
		w := start(t, kind, ownership.NoRow, ownership.Ready, ownership.NoProof)
		uid := w.uid
		done := w.apply()
		line := fmt.Sprintf("adopt_uid = %q", uid)
		if text := strings.Join(done.applyErrs, "\n"); !strings.Contains(text, line) {
			t.Errorf("the error doesn't have %s: %q", line, done.applyErrs)
		}
		if got := w.sent(); got != "" {
			t.Errorf("sent %q for somebody else's object", got)
		}
		w.set(map[string]any{adoptUIDAttribute: uid})
		w.applies()
		w.keeps(uid)
		w.settled()
	})
}
