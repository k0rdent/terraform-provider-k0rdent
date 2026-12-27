package provider

import (
	"fmt"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// theNewRowGoes takes the new address out of the configuration again. The
// refresh of that apply records in the old row that another one has the object,
// and the new row goes right after. The object is the old row's alone then, but
// its private data still says otherwise.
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

// Without a refresh, only the record of an earlier one says that another row
// has the object. That row can be gone, so a delete that believed the record
// could drop the last row and leave the object behind.
func TestADeleteWithoutARefreshDoesNotTrustAnEarlierCount(t *testing.T) {
	t.Parallel()
	eachTakenOver(t, func(t *testing.T, kind string) {
		t.Run("destroy", func(t *testing.T) {
			t.Parallel()
			s := takenOver(t, kind)
			s.theNewRowGoes()
			planned := s.w.core().start().planDelete(s.old)
			s.refusesToGuess(s.w.core().start().apply(t.Context(), s.old.value, planned))
		})
		t.Run("replace", func(t *testing.T) {
			t.Parallel()
			s := takenOver(t, kind)
			s.theNewRowGoes()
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
				// A derived ID can't be replaced with the same token.
				containsAll(t, "the refused plan", strings.Join(errs, "\n"), "The create token derives an ID already held in state")
				s.w.keeps(s.uid)
				return
			}
			s.refusesToGuess(s.w.core().start().apply(t.Context(), s.old.value, protoPlan{state: null, private: second.private}))
		})
	})
}

// A normal destroy refreshes in one provider process, plans the deletes in the
// next and applies in a third. Both rows go, and nothing orders them. If the
// old row is first both times, nothing has shown the new one yet. Its delete
// fails, the new row leaves the object to it, and the next destroy deletes it.
// So in every order one row keeps the object until a single delete goes out.
func TestADestroyAfterItsOwnRefreshDeletesTheObjectOnce(t *testing.T) {
	t.Parallel()
	eachTakenOver(t, func(t *testing.T, kind string) {
		for i := range 4 {
			oldPlansFirst, oldGoesFirst := i&1 > 0, i&2 > 0
			t.Run(fmt.Sprintf("oldPlansFirst=%t,oldGoesFirst=%t", oldPlansFirst, oldGoesFirst), func(t *testing.T) {
				t.Parallel()
				s := takenOver(t, kind)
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
				if want := oldPlansFirst && oldGoesFirst; refused != want {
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
