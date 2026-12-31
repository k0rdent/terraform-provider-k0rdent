package provider

import (
	"context"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

// Each command in the table starts with a refresh and runs to completion.
// Separate tests cover changes after planning, skipped
// refreshes, and interruptions.

// ruleKind is a kind with what a configuration needs to take its object over.
type ruleKind struct {
	kind  string
	proof ownership.Proof
	// open is a change that an update of the object makes. Without one, the API
	// can't change the kind.
	open map[string]any
	// writes is what the change sends.
	writes string
	// fixed are other values of the settings that no update can change.
	fixed map[string]any
	// moved are such settings that the platform shows, for one that no
	// configuration here can have.
	moved map[string]any
}

func ruleKinds() []ruleKind {
	renamed := map[string]any{nameDisplayName: "renamed"}
	return []ruleKind{
		{
			kind: ownership.InstanceGroup, proof: ownership.UIDProof, writes: "scale",
			open: map[string]any{nameNodePool: map[string]any{"gpu-workers": map[string]any{"size": 2}}},
			fixed: map[string]any{
				nameClusterType: ownedRegionPath + "/compute/cluster-types/another",
				nameSSHAccess:   []any{map[string]any{"username": "root", "ssh_public_keys": []any{otherUserKey}}},
			},
		},
		{
			kind: ownership.FileStore, proof: ownership.DerivedProof, open: map[string]any{"capacity_gib": 2048}, writes: updates,
			fixed: map[string]any{"share_type": "another"},
		},
		{
			kind: ownership.Webhook, proof: ownership.UIDProof,
			open: map[string]any{"secret_wo_version": 2}, writes: "rotate",
		},
		{
			kind: ownership.Project, proof: ownership.DerivedProof, open: renamed, writes: updates,
			moved: map[string]any{nameRegion: "us-other-1"},
		},
		{
			kind: ownership.VPCPeering, proof: ownership.TokenProof,
			fixed: map[string]any{
				nameRemoteVPC: ownedRegionPath + "/projects/other/networking/vpcs/another", nameDisplayName: "renamed",
				nameDescription: "another", "tags": map[string]any{"team": "another"},
			},
		},
	}
}

const (
	updates      = "update"
	otherUserKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
)

func eachRuleKind(t *testing.T, run func(t *testing.T, k ruleKind)) {
	t.Helper()
	for _, k := range ruleKinds() {
		t.Run(k.kind, func(t *testing.T) {
			t.Parallel()
			run(t, k)
		})
	}
}

// takeAway deletes the live object the way somebody else would.
func (w *ownedWorld) takeAway() {
	w.t.Helper()
	at := w.path()
	if w.cell.Kind.Name == ownership.Webhook {
		at = w.kind.collection + "/" + w.liveUID()
	}
	w.p.must(http.MethodDelete, at, nil)
	if w.cell.Kind.Name != ownership.Webhook {
		w.p.await(at, "")
	}
}

// putAnother makes another object like the last one the provider created.
func (w *ownedWorld) putAnother() {
	w.t.Helper()
	w.p.must(http.MethodPost, w.p.posted.path, w.p.posted.body)
	if w.cell.Kind.Settles {
		w.p.await(w.path(), settledState)
	}
}

// sendsNothing checks that a command left the live object alone.
func (w *ownedWorld) sendsNothing(uid string) {
	w.t.Helper()
	if got := w.sent(); got != "" {
		w.t.Errorf("sent %q for an object that isn't this row's", got)
	}
	w.keeps(uid)
}

// Rule 2: a row belongs to one UID, and every write and delete checks it.
func TestOwnershipRule_ARowNeverWritesToAnotherObject(t *testing.T) {
	t.Parallel()
	replaced := func(w *ownedWorld) string {
		w.takeAway()
		w.putAnother()
		return w.liveUID()
	}
	eachRuleKind(t, func(t *testing.T, k ruleKind) {
		t.Run("destroy without a refresh", func(t *testing.T) {
			t.Parallel()
			w := start(t, k.kind, ownership.ReadyRow, ownership.Ready, ownership.NoProof)
			w.skipRefresh = true
			another := replaced(w)
			done := w.core().destroy(t.Context(), w.row)
			if done.row != nil {
				t.Errorf("the row for an object that's gone is still there: %q %q", done.planErrs, done.applyErrs)
			}
			w.sendsNothing(another)
		})
		if k.open == nil {
			return
		}
		t.Run("change after the plan", func(t *testing.T) {
			t.Parallel()
			w := start(t, k.kind, ownership.ReadyRow, ownership.Ready, ownership.NoProof)
			w.set(k.open)
			another := ""
			w.between = func() { another = replaced(w) }
			if done := w.apply(); len(done.planErrs) > 0 || len(done.applyErrs) == 0 {
				t.Errorf("want an error of the apply, got %q %q", done.planErrs, done.applyErrs)
			}
			w.sendsNothing(another)
		})
	})
}

// TestOwnershipRule_ACreateLeavesALaterObjectAlone checks rule 3. The provider
// must verify ownership before changing an object, even if the name
// was free at plan time.
func TestOwnershipRule_ACreateLeavesALaterObjectAlone(t *testing.T) {
	t.Parallel()
	eachRuleKind(t, func(t *testing.T, k ruleKind) {
		w := start(t, k.kind, ownership.NoRow, ownership.Ready, ownership.NoProof)
		w.takeAway()
		if k.kind == ownership.Webhook {
			w.createsBesideALaterWebhook()
			return
		}
		w.between = w.putAnother
		done := w.apply()
		if len(done.planErrs) > 0 || len(done.applyErrs) == 0 || done.row != nil {
			t.Errorf("want an error of the apply and no row, got %q %q %+v", done.planErrs, done.applyErrs, done.row)
		}
		uid := w.liveUID()
		containsAll(t, "the error", strings.Join(done.applyErrs, "\n"), adoptLine(uid))
		w.sendsNothing(uid)
	})
}

// createsBesideALaterWebhook checks the kind without a name that could be taken.
// The create makes its own subscription and leaves the later one as it is.
func (w *ownedWorld) createsBesideALaterWebhook() {
	w.t.Helper()
	var later []map[string]any
	w.between = func() {
		w.putAnother()
		later = w.liveObjects()
	}
	done := w.apply()
	if done.failed() || done.row == nil || w.sent() != "create" {
		w.t.Fatalf("want one create, sent %q: %q %q", w.sent(), done.planErrs, done.applyErrs)
	}
	live := w.liveObjects()
	if len(later) != 1 || len(live) != 2 || !slices.ContainsFunc(live, func(o map[string]any) bool { return reflect.DeepEqual(o, later[0]) }) {
		w.t.Errorf("the later subscription changed: before %v, now %v", later, live)
	}
	if len(later) == 1 && w.boundTo(done.row) == later[0]["id"] {
		w.t.Error("the row is bound to the later subscription")
	}
}

// openTakeover is an apply with an empty state over an object of an earlier
// run, with a change that hasn't reached it.
func (k ruleKind) openTakeover(t *testing.T) *ownedWorld {
	t.Helper()
	w := start(t, k.kind, ownership.NoRow, ownership.Ready, k.proof)
	w.set(k.open)
	return w
}

// stopBefore interrupts the takeover before the specified request after
// planning. Requests start at 1, and 0 disables interruption. It returns the
// request count and the index of the last request that read the object. Later
// reads only supply warnings.
func (w *ownedWorld) stopBefore(request int32) (done coreRun, requests, last int32) {
	w.t.Helper()
	ctx, stop := context.WithCancel(w.t.Context())
	defer stop()
	var count, object atomic.Int32
	w.between = func() {
		w.p.gate = func(path string) {
			n := count.Add(1)
			if path == w.readPath() {
				object.Store(n)
			}
			if n == request {
				stop()
				w.p.refuseReadsOf("/") // A reply could arrive before cancellation.
			}
		}
	}
	done = w.core().apply(ctx, nil)
	w.between = nil
	w.p.openGate()
	w.p.allowReads()
	return done, count.Load(), object.Load()
}

// TestOwnershipRule_AStoppedTakeoverSavesNoRow checks rule 4. An interrupted
// takeover saves no row. The next normal apply adopts the same object and
// sends the remaining changes.
func TestOwnershipRule_AStoppedTakeoverSavesNoRow(t *testing.T) {
	t.Parallel()
	eachRuleKind(t, func(t *testing.T, k ruleKind) {
		whole := k.openTakeover(t)
		done, requests, last := whole.stopBefore(0)
		if done.failed() || last < 2 {
			t.Fatalf("a takeover that nothing stops read the object last at %d: %q %q", last, done.planErrs, done.applyErrs)
		}
		whole.keeps(whole.uid)
		if got := whole.sent(); got != k.writes {
			t.Errorf("the takeover sent %q, want %q", got, k.writes)
		}
		whole.row = done.row
		whole.settled()
		for request := int32(1); request <= requests; request++ {
			t.Run(fmt.Sprintf("before read %d", request), func(t *testing.T) {
				t.Parallel()
				w := k.openTakeover(t)
				uid := w.uid
				done, made, _ := w.stopBefore(request)
				if made < request {
					t.Fatalf("the takeover ended after %d reads", made)
				}
				// Terraform taints a row returned with a create error.
				if done.row != nil && (request <= last || len(done.applyErrs) > 0) || done.row == nil && len(done.applyErrs) == 0 {
					t.Fatalf("a stopped takeover left the row %+v and said %q", done.row, done.applyErrs)
				}
				w.row = done.row
				w.applies()
				w.keeps(uid)
				w.settled()
			})
		}
	})
}

// TestOwnershipRule_ATakeoverRefusesAnotherFixedSetting checks rule 4. The
// error must name the immutable setting that differs.
func TestOwnershipRule_ATakeoverRefusesAnotherFixedSetting(t *testing.T) {
	t.Parallel()
	eachRuleKind(t, func(t *testing.T, k ruleKind) {
		refuses := func(name string, differ func(w *ownedWorld)) {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				w := start(t, k.kind, ownership.NoRow, ownership.Ready, ownership.UIDProof)
				differ(w)
				done := w.apply()
				if len(done.planErrs) > 0 || len(done.applyErrs) == 0 || done.row != nil {
					t.Fatalf("want an error of the apply and no row, got %q %q %+v", done.planErrs, done.applyErrs, done.row)
				}
				containsAll(t, "the refusal", strings.Join(done.applyErrs, "\n"), "another `"+name+"` than the configuration")
				w.sendsNothing(w.uid)
			})
		}
		for name, value := range k.fixed {
			refuses(name, func(w *ownedWorld) { w.set(map[string]any{name: value}) })
		}
		for name, value := range k.moved {
			refuses(name, func(w *ownedWorld) { w.p.showAs(w.uid, func(o map[string]any) { o[name] = value }) })
		}
	})
}

// TestOwnershipRule_AStoppedCreateIsFinishedByTheNextApply checks rule 5. If
// this run creates the object and is interrupted, the row remains untainted.
// The next apply resumes work on the same object.
func TestOwnershipRule_AStoppedCreateIsFinishedByTheNextApply(t *testing.T) {
	t.Parallel()
	eachRuleKind(t, func(t *testing.T, k ruleKind) {
		w := start(t, k.kind, ownership.NoRow, ownership.Absent, ownership.NoProof)
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		w.p.interruptAfterCreate(stop)
		w.row = w.core().apply(ctx, nil).row
		uid := w.liveUID()
		if w.row == nil || w.row.tainted || w.boundTo(w.row) != uid {
			t.Fatalf("the stopped create of %s left the row %+v", uid, w.row)
		}
		w.p.forget()
		w.applies()
		w.sendsNothing(uid)
		w.settled()
	})
}

// TestOwnershipRule_AnAdoptOnlyProviderSendsNothing checks rule 7. Only
// clusters support `adopt_only` in the resource block. Enabling it in the
// provider block prevents changes to other resource types.
func TestOwnershipRule_AnAdoptOnlyProviderSendsNothing(t *testing.T) {
	t.Parallel()
	refuses := func(t *testing.T, w *ownedWorld, done coreRun, row *coreRow, says string) {
		t.Helper()
		if len(done.planErrs) != 1 || done.row != row {
			t.Errorf("want one error of the plan and the row from before, got %q and %+v", done.planErrs, done.row)
		}
		containsAll(t, "the refusal", strings.Join(done.planErrs, "\n"), says)
		w.sendsNothing(w.uid)
	}
	eachRuleKind(t, func(t *testing.T, k ruleKind) {
		t.Run("create", func(t *testing.T) {
			t.Parallel()
			w := start(t, k.kind, ownership.NoRow, ownership.Absent, ownership.NoProof)
			w.adoptOnly = true
			refuses(t, w, w.core().apply(t.Context(), nil), nil, "Adopt-only cannot create or replace a resource")
		})
		t.Run("delete", func(t *testing.T) {
			t.Parallel()
			w := start(t, k.kind, ownership.ReadyRow, ownership.Ready, ownership.NoProof)
			w.adoptOnly, w.skipRefresh = true, true
			refuses(t, w, w.core().destroy(t.Context(), w.row), w.row, "Adopt-only cannot delete a resource")
		})
	})
}
