package provider

import (
	"fmt"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// theNewRowGoes removes the new address from the configuration. During
// refresh, the old row records that both rows refer to the object. Apply then
// removes the new row, so the old row's private data still indicates a second
// row that no longer exists.
func (s twoRows) theNewRowGoes() {
	t := s.w.t
	t.Helper()
	p := s.w.core().start()
	s.refreshes(p)
	gone := p.planDelete(s.now)
	if _, errs := p.tryPlanBeside(s.old.value, s.old.private); len(errs) > 0 {
		t.Fatalf("the plan of the row that stays failed: %q", errs)
	}
	done := s.w.core().start().apply(t.Context(), s.now.value, gone)
	if errs := diagnosticErrors(done.diags); len(errs) > 0 || !done.state.IsNull() {
		t.Fatalf("the new row stayed: %q", errs)
	}
	s.w.keeps(s.uid)
	if got := s.w.sent(); got != "" {
		t.Fatalf("dropping the new row sent %q", got)
	}
}

// refusesToGuess checks that a delete failed without a request, and that a
// destroy with a refresh then removes the object.
func (s twoRows) refusesToGuess(done applied) {
	t := s.w.t
	t.Helper()
	containsAll(t, "the refusal", strings.Join(diagnosticErrors(done.diags), "\n"),
		"Another address may hold", s.w.at, "`-refresh=false`", "Nothing was deleted")
	if done.state.IsNull() {
		t.Fatal("the delete dropped the only row of the object")
	}
	if got := s.w.sent(); got != "" {
		t.Errorf("the refused delete sent %q", got)
	}
	s.w.keeps(s.uid)

	run := s.w.core().destroy(t.Context(), &coreRow{value: done.state, private: done.private})
	if run.failed() || run.row != nil {
		t.Fatalf("the destroy with a refresh failed: %q %q", run.planErrs, run.applyErrs)
	}
	if uid := s.w.liveUID(); uid != "" {
		t.Errorf("the destroy with a refresh left %s behind", uid)
	}
}

// TestADeleteWithoutARefreshDoesNotTrustAnEarlierCount checks that a stale
// count can't authorize dropping a row. The other row may already be gone,
// leaving the object unmanaged.
func TestADeleteWithoutARefreshDoesNotTrustAnEarlierCount(t *testing.T) {
	t.Parallel()
	eachTakenOver(t, func(t *testing.T, kind string) {
		t.Run("destroy", func(t *testing.T) {
			t.Parallel()
			s := takenOver(t, kind)
			s.w.command = "the apply"
			s.theNewRowGoes()
			s.w.command = "the destroy"
			planned := s.w.core().start().planDelete(s.old)
			s.refusesToGuess(s.w.core().start().apply(t.Context(), s.old.value, planned))
		})
		t.Run("replace", func(t *testing.T) {
			t.Parallel()
			s := takenOver(t, kind)
			s.w.command = "the apply"
			s.theNewRowGoes()
			s.w.command = "the destroy"
			// Terraform plans the row, then a create with the private data of
			// that plan, and gives the delete the private data of the create.
			p := s.w.core().start()
			first, errs := p.tryPlanBeside(s.old.value, s.old.private)
			if len(errs) > 0 {
				t.Fatalf("the plan of the row failed: %q", errs)
			}
			null := tftypes.NewValue(p.obj, nil)
			second, errs := p.tryPlanBeside(null, first.private)
			if len(errs) > 0 {
				t.Fatalf("the plan of the create failed: %q", errs)
			}
			s.refusesToGuess(s.w.core().start().apply(t.Context(), s.old.value, protoPlan{state: null, private: second.private}))
		})
	})
}

// TestADestroyAfterItsOwnRefreshDeletesTheObjectOnce models separate provider
// instances for refresh, delete planning, and apply. All four orders must produce
// exactly one delete request. If the provider can't name its command, the old
// row's delete fails if it comes first in both planning and apply, because the
// provider hasn't seen the new row. The old row then keeps the object until the
// next destroy.
func TestADestroyAfterItsOwnRefreshDeletesTheObjectOnce(t *testing.T) {
	t.Parallel()
	eachTakenOver(t, func(t *testing.T, kind string) {
		for i := range 8 {
			oldPlansFirst, oldGoesFirst, named := i&1 > 0, i&2 > 0, i&4 > 0
			t.Run(fmt.Sprintf("oldPlansFirst=%t,oldGoesFirst=%t,named=%t", oldPlansFirst, oldGoesFirst, named), func(t *testing.T) {
				t.Parallel()
				s := takenOver(t, kind)
				if named {
					s.w.command = "the destroy"
				}
				s.refreshes(s.w.core().start())
				p, plans := s.w.core().start(), map[*coreRow]protoPlan{}
				for _, row := range inOrder(oldPlansFirst, s.old, s.now) {
					plans[row] = p.planDelete(row)
				}
				last, refused := s.w.core().start(), false
				for _, row := range inOrder(oldGoesFirst, s.old, s.now) {
					done := last.apply(t.Context(), row.value, plans[row])
					if errs := diagnosticErrors(done.diags); len(errs) > 0 {
						refused = true
						containsAll(t, "the refusal", strings.Join(errs, "\n"), "Another address may hold", "Nothing was deleted")
						row.value, row.private = done.state, done.private
					}
				}
				if want := oldPlansFirst && oldGoesFirst && !named; refused != want {
					t.Fatalf("a delete was refused: %t, want %t", refused, want)
				}
				if refused {
					s.oldRowKeepsIt()
				}
				if got := s.w.sent(); got != "delete" || s.w.liveUID() != "" {
					t.Errorf("sent %q and left %q, want one delete", got, s.w.liveUID())
				}
			})
		}
	})
}

// oldRowKeepsIt checks that the refused row still has its object, and destroys
// that row.
func (s twoRows) oldRowKeepsIt() {
	s.w.t.Helper()
	if got := s.w.sent(); got != "" {
		s.w.t.Errorf("the refused destroy sent %q", got)
	}
	s.w.keeps(s.uid)
	if got := s.w.boundTo(s.old); got != s.uid {
		s.w.t.Errorf("the refused row is bound to %q, want %q", got, s.uid)
	}
	if run := s.w.core().destroy(s.w.t.Context(), s.old); run.failed() || run.row != nil {
		s.w.t.Errorf("the next destroy failed: %q %q", run.planErrs, run.applyErrs)
	}
}
