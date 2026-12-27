package provider

import (
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/fake"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

// Each test here is a way a run was once left stuck, or once made a second
// object, taken to its end: the next plain apply finishes the work and the one
// after it has nothing to do, or a teardown leaves nothing behind.

// start is a cell of the table a sequence starts from.
func start(t *testing.T, kind string, row ownership.Row, live ownership.Live, proof ownership.Proof) *ownedWorld {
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
	w := newOwnedWorld(t, cell, 1, api)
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

// tearsDown is a teardown that may have lost its state: an `adopt_only` apply,
// which sends nothing, and a destroy.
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

// A create without a name can't be found again, so a retry would make a second
// object. It isn't sent.
func TestOwnershipGroup_SecondObject(t *testing.T) {
	t.Parallel()
	each(t, unnamedKinds, func(t *testing.T, kind string) {
		w := start(t, kind, ownership.NoRow, ownership.Absent, ownership.Unnamed)
		for range 2 {
			done := w.apply()
			if len(done.applyErrs) == 0 || len(done.planErrs) > 0 {
				t.Errorf("want a refusal of the apply alone, got %q %q", done.planErrs, done.applyErrs)
			}
			containsAll(t, "the plan's warnings", strings.Join(done.planWarns, "\n"), "create_token")
			if got := w.sent(); got != "" {
				t.Errorf("sent %q for an object without a name", got)
			}
		}
	})
}
