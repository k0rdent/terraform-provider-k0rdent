package provider

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/fake"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

func TestReplacementTakeoverWarnsAboutRemovalsOnlyAfterItCanCompare(t *testing.T) {
	t.Parallel()
	api, err := fake.New(fake.Options{TokenLifetime: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	kinds := ownership.Kinds()
	kind := kinds[slices.IndexFunc(kinds, func(k ownership.Kind) bool { return k.Name == ownership.FileStore })]
	w := newRenamedWorldWith(t, ownership.Replacement{
		Kind: kind, Row: ownership.ReadyRow, Order: ownership.DeleteFirst, There: ownership.Ready,
		Proof: ownership.UIDProof, Command: ownership.Apply,
	}, 1, api, map[string]any{nameConsumers: map[string]any{"10.0.0.4": map[string]any{}}})
	w.set(map[string]any{nameConsumers: map[string]any{}})
	w.p.showAs(w.next.uid, func(o map[string]any) { o["state"] = creatingState })
	w.p.forget()
	busy := w.run()
	warned := strings.Join(busy.planWarns, "\n")
	if len(busy.planErrs) != 0 || len(busy.applyErrs) == 0 || busy.row == nil || w.sent() != "" ||
		!strings.Contains(warned, "Could not compare") || strings.Contains(warned, takeoverRemovalSummary) {
		t.Fatalf("busy plan warnings %q, errors %q %q, row present %t, writes %q",
			busy.planWarns, busy.planErrs, busy.applyErrs, busy.row != nil, w.sent())
	}
	w.p.showTheTruth()
	w.p.forget()
	ready := w.run()
	if ready.failed() || ready.row == nil || w.sent() != "update, delete, update" {
		t.Fatalf("ready plan errors %q %q, row present %t, writes %q", ready.planErrs, ready.applyErrs, ready.row != nil, w.sent())
	}
	containsAll(t, "ready plan warning", strings.Join(ready.planWarns, "\n"), takeoverRemovalSummary+nameConsumers, "10.0.0.4")
}
