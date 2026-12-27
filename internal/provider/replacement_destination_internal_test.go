package provider

import (
	"maps"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/fake"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

// destination is something about the object under the new name that its
// takeover refuses.
type destination struct {
	kind, name string
	// config is more of the configuration, for both objects.
	config map[string]any
	shows  func(object map[string]any)
	// only is when the object can show it, or "" for each time.
	only string
}

const (
	// beforeThePlan is a plan that sees it.
	beforeThePlan = "before the plan"
	// sinceThePlan is a plan that saw an object that fits.
	sinceThePlan = "since the plan"
	// sinceABusyPlan is a plan that saw an object that hadn't settled.
	sinceABusyPlan = "since a plan that saw it busy"
)

func kindNamed(t *testing.T, name string) ownership.Kind {
	t.Helper()
	for _, kind := range ownership.Kinds() {
		if kind.Name == name {
			return kind
		}
	}
	t.Fatalf("no kind %q", name)
	return ownership.Kind{}
}

// destinationWorld is a replacement onto an object that `adopt_uid` names.
func destinationWorld(t *testing.T, d destination, when string, n int, api *fake.Transport) *renamedWorld {
	t.Helper()
	w := newRenamedWorldWith(t, ownership.Replacement{
		Kind: kindNamed(t, d.kind), Row: ownership.ReadyRow, Order: ownership.DeleteFirst, There: ownership.Ready,
		Proof: ownership.UIDProof, Command: ownership.Apply,
	}, n, api, d.config)
	switch when {
	case beforeThePlan:
		w.p.showAs(w.next.uid, d.shows)
	case sinceABusyPlan:
		w.p.showAs(w.next.uid, showing(map[string]any{"state": creatingState}))
	}
	w.between = func() {
		w.p.showAsIs(w.next.uid)
		w.p.showAs(w.next.uid, d.shows)
	}
	return w
}

func (w *renamedWorld) keepsItsObject() {
	w.t.Helper()
	done := w.run()
	if len(done.planErrs) > 0 {
		w.t.Errorf("the plan failed, and so would a destroy: %q", done.planErrs)
	}
	got, want := w.ended(done), ownership.ReplacementEnd{Exit: ownership.ApplyFails, Row: ownership.Kept, Own: ownership.Untouched}
	if got != want {
		w.t.Errorf("got %+v, want %+v\nplan %q\napply %q", got, want, done.planWarns, done.applyErrs)
	}
}

// TestAReplacementOntoASettledDestination says what the refusals above don't:
// the next plan compares the object once it's ready, and the apply works.

func showing(fields map[string]any) func(map[string]any) {
	return func(o map[string]any) { maps.Copy(o, fields) }
}

func (p *ownedPlatform) showAsIs(uid string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.shown, uid)
}

// TestAccOwnership_ATakeoverMayChangeTheDestination covers both orders on the
// CLI. The takeover grows the store, and with create_before_destroy the delete
// comes after that. It mustn't take the new size for somebody else's change.
