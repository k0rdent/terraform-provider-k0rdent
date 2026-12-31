package provider

import (
	"slices"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

func TestAccOwnership_BusyReplacementOmitsUnconfirmedRemovalWarning(t *testing.T) {
	cli, api := onEachCLI(t)
	kinds := ownership.Kinds()
	kind := kinds[slices.IndexFunc(kinds, func(k ownership.Kind) bool { return k.Name == ownership.FileStore })]
	w := newRenamedWorldWith(t, ownership.Replacement{
		Kind: kind, Row: ownership.ReadyRow, Order: ownership.DeleteFirst, There: ownership.Ready,
		Proof: ownership.UIDProof, Command: ownership.Apply,
	}, 1, api, map[string]any{nameConsumers: map[string]any{"10.0.0.4": map[string]any{}}})
	w.cli = cli
	w.set(map[string]any{nameConsumers: map[string]any{}})
	w.p.showAs(w.next.uid, func(o map[string]any) { o["state"] = creatingState })
	w.p.forget()
	c := w.onTheCLI()
	busy := c.apply(t.Context(), w.row)
	t.Logf("busy target: plan warnings %q, apply warnings %q, writes %q", busy.planWarns, busy.applyWarn, w.sent())
	warnings := strings.Join(append(slices.Clone(busy.planWarns), busy.applyWarn...), "\n")
	if len(busy.planErrs) != 0 || len(busy.applyErrs) == 0 || busy.row == nil ||
		w.boundTo(busy.row) != w.own.uid || w.sent() != "" ||
		!strings.Contains(warnings, "Could not compare") || strings.Contains(warnings, takeoverRemovalSummary) {
		t.Fatalf("busy plan errors %q, apply errors %q, row present %t", busy.planErrs, busy.applyErrs, busy.row != nil)
	}
	w.p.showTheTruth()
	w.p.forget()
	ready := c.next(t.Context())
	t.Logf("ready target: plan warnings %q, writes %q", ready.planWarns, w.sent())
	if ready.failed() || ready.row == nil || w.boundTo(ready.row) != w.next.uid {
		t.Fatalf("ready plan errors %q, apply errors %q, row present %t", ready.planErrs, ready.applyErrs, ready.row != nil)
	}
	containsAll(t, "ready plan warning", strings.Join(ready.planWarns, "\n"), takeoverRemovalSummary+nameConsumers, "10.0.0.4")
}
