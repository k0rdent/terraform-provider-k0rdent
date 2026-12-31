package provider

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

// Two rows can refer to the same object during a create_before_destroy
// replacement or a rename that reuses the token at a new address. Once the new
// row adopts the object, deleting the old row must leave the object intact.

// takenOverKinds find an object of an earlier run, each with what proves it.
var takenOverKinds = map[string]ownership.Proof{
	ownership.Cluster: ownership.TokenProof, ownership.Network: ownership.TokenProof, ownership.Subnet: ownership.TokenProof,
	ownership.SecurityGroup: ownership.TokenProof, ownership.VPCPeering: ownership.TokenProof,
	ownership.FileStore: ownership.DerivedProof, ownership.Project: ownership.DerivedProof,
	ownership.InstanceGroup: ownership.UIDProof, ownership.Webhook: ownership.UIDProof,
}

// twoRows is an object that two rows hold.
type twoRows struct {
	w        *ownedWorld
	uid      string
	old, now *coreRow
	// took is the process whose create took the object over.
	took *protocolRun
}

// madeEarlier pairs an existing object and its state row with a configuration
// that identifies it. For resources that require `adopt_uid`, the test creates
// the object before adding its UID to the configuration.
func madeEarlier(t *testing.T, kind string) *ownedWorld {
	t.Helper()
	w := start(t, kind, ownership.NoRow, ownership.Absent, takenOverKinds[kind])
	byUID := takenOverKinds[kind] == ownership.UIDProof
	if byUID {
		w.set(map[string]any{adoptUIDAttribute: nil})
	}
	w.applies()
	w.at = rowText(t, w.row, "id")
	if byUID {
		w.set(map[string]any{adoptUIDAttribute: w.boundTo(w.row)})
	}
	return w
}

func takenOver(t *testing.T, kind string) twoRows {
	t.Helper()
	w := madeEarlier(t, kind)
	s := twoRows{w: w, uid: w.boundTo(w.row), old: w.row, took: w.core().start()}
	w.p.forget()
	null := tftypes.NewValue(s.took.obj, nil)
	done := s.took.apply(t.Context(), null, s.took.plan(null, nil))
	if errs := diagnosticErrors(done.diags); len(errs) > 0 {
		t.Fatalf("the takeover failed: %q", errs)
	}
	s.now = &coreRow{value: done.state, private: done.private}
	if got := w.boundTo(s.now); got != s.uid {
		t.Fatalf("the create bound %q, want %q", got, s.uid)
	}
	if kind == ownership.Webhook {
		// It sends the secret, which it can't compare.
		if got := w.sent(); got != "rotate" {
			t.Fatalf("the takeover sent %q", got)
		}
		w.p.forget()
	}
	return s
}

// leaves checks that the provider removes the old row without sending a
// request and plans no further changes for the new row.
func (s twoRows) leaves(done applied) {
	s.w.t.Helper()
	s.leavesAfter("", done)
}

// leavesAfterCreate is leaves for a row that the same run created.
func (s twoRows) leavesAfterCreate(done applied) {
	s.w.t.Helper()
	s.leavesAfter("create", done)
}

func (s twoRows) leavesAfter(sent string, done applied) {
	t := s.w.t
	t.Helper()
	if errs := diagnosticErrors(done.diags); len(errs) > 0 || !done.state.IsNull() {
		t.Fatalf("the old row stayed: %q", errs)
	}
	if got := s.w.sent(); got != sent {
		t.Errorf("sent %q, want %q", got, sent)
	}
	s.w.keeps(s.uid)
	text := strings.Join(warningsOf(done.diags), "\n")
	containsAll(t, "the warning of the old row's delete", text, "The replacement adopted the same object", "This run's replacement, or another address, now holds", s.w.at, "new `create_token`")
	s.w.row = s.now
	s.w.settled()
}

func eachTakenOver(t *testing.T, run func(t *testing.T, kind string)) {
	t.Helper()
	for kind := range takenOverKinds {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			run(t, kind)
		})
	}
}

// Terraform hands the delete of a tainted row no private data.
func TestTheOldRowsDeleteLeavesAnObjectThisRunTookOver(t *testing.T) {
	t.Parallel()
	eachTakenOver(t, func(t *testing.T, kind string) {
		for name, private := range map[string]bool{"tainted": false, "removed": true} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				s := takenOver(t, kind)
				var held []byte
				if private {
					held = s.old.private
				}
				s.leaves(s.took.destroy(s.old.value, held))
			})
		}
	})
}

// The same process can go on to another command, as a debug server does. The
// row that took the object over still owns it.
func TestTheRowThatTookAnObjectOverDeletesIt(t *testing.T) {
	t.Parallel()
	eachTakenOver(t, func(t *testing.T, kind string) {
		s := takenOver(t, kind)
		done := s.took.destroy(s.now.value, s.now.private)
		if errs := diagnosticErrors(done.diags); len(errs) > 0 {
			t.Fatalf("destroy failed: %q", errs)
		}
		if uid := s.w.liveUID(); uid != "" {
			t.Errorf("destroy left %s behind", uid)
		}
	})
}

// refreshes reads both rows concurrently, withholding both responses until
// both reads start. Webhook rows share a single list request, so the test
// reads them in sequence.
func (s twoRows) refreshes(p *protocolRun) {
	t := s.w.t
	t.Helper()
	if s.w.cell.Kind.Name == ownership.Webhook {
		// One request answers the reads of both, so neither can wait for the other.
		for _, row := range []*coreRow{s.now, s.old} {
			row.value, row.private = p.read(row.value, row.private)
		}
		return
	}
	var asked sync.WaitGroup
	var reads atomic.Int32
	asked.Add(2)
	s.w.p.gate = func(string) {
		if reads.Add(1) <= 2 {
			asked.Done()
			asked.Wait()
		}
	}
	type answer struct {
		row  *coreRow
		resp *tfprotov6.ReadResourceResponse
		err  error
	}
	answers := make(chan answer, 2)
	for _, row := range []*coreRow{s.old, s.now} {
		req := &tfprotov6.ReadResourceRequest{TypeName: p.typeName, CurrentState: p.dynamic(row.value), Private: row.private}
		go func() {
			resp, err := p.ps.ReadResource(t.Context(), req)
			answers <- answer{row, resp, err}
		}()
	}
	for range 2 {
		a := <-answers
		if a.err != nil {
			t.Fatal(a.err)
		}
		if errs := diagnosticErrors(a.resp.Diagnostics); len(errs) > 0 {
			t.Fatalf("read: %v", errs)
		}
		a.row.value, a.row.private = p.value(a.resp.NewState), a.resp.Private
	}
	s.w.p.openGate()
}

func (s twoRows) warnsOfTheDelete(plan protoPlan) {
	s.w.t.Helper()
	containsAll(s.w.t, "the plan's warning", strings.Join(plan.warnings, "\n"), "This plan can delete an object that another address keeps",
		s.w.at, s.uid, "-refresh=false", "`terraform state rm`", "check that the plan replaces nothing else")
}

func (r *protocolRun) planDelete(row *coreRow) protoPlan {
	r.t.Helper()
	null := tftypes.NewValue(r.obj, nil)
	r.planned = true
	resp, err := r.ps.PlanResourceChange(context.Background(), &tfprotov6.PlanResourceChangeRequest{
		TypeName: r.typeName, PriorState: r.dynamic(row.value), ProposedNewState: r.dynamic(null), Config: r.dynamic(null), PriorPrivate: row.private,
	})
	if err != nil {
		r.t.Fatal(err)
	}
	if errs := diagnosticErrors(resp.Diagnostics); len(errs) > 0 {
		r.t.Fatalf("the plan of a delete failed: %q", errs)
	}
	return protoPlan{state: null, private: resp.PlannedPrivate, warnings: warningsOf(resp.Diagnostics)}
}

// The run stopped after the takeover and before the old row's delete, so the
// next plan finds both rows in state. Nothing orders their plans. Terraform
// plans the delete of a deposed copy again while it applies, and that plan sees
// no other row.
func TestAPlanLeavesTheObjectTwoRowsHold(t *testing.T) {
	t.Parallel()
	eachTakenOver(t, func(t *testing.T, kind string) {
		t.Run("the old row first", func(t *testing.T) {
			t.Parallel()
			s := takenOver(t, kind)
			p := s.w.core().start()
			s.refreshes(p)
			old := p.planDelete(s.old)
			if _, errs := p.tryPlanBeside(s.now.value, s.now.private); len(errs) > 0 {
				t.Fatalf("the plan of the new row failed: %q", errs)
			}
			s.leaves(s.w.core().start().apply(t.Context(), s.old.value, old))
		})
		t.Run("the new row first", func(t *testing.T) {
			t.Parallel()
			s := takenOver(t, kind)
			p := s.w.core().start()
			s.refreshes(p)
			if _, errs := p.tryPlanBeside(s.now.value, s.now.private); len(errs) > 0 {
				t.Fatalf("the plan of the new row failed: %q", errs)
			}
			s.leaves(s.w.core().start().apply(t.Context(), s.old.value, p.planDelete(s.old)))
		})
		t.Run("planned again while it applies", func(t *testing.T) {
			t.Parallel()
			s := takenOver(t, kind)
			s.refreshes(s.w.core().start())
			p := s.w.core().start()
			s.leaves(p.apply(t.Context(), s.old.value, p.planDelete(s.old)))
		})
		// If the old row is planned for deletion before the provider sees the
		// new row, its refresh has no sign of that row. The new row then plans an
		// update, and Terraform plans that again in the apply before the delete.
		t.Run("the old row can't see the new one", func(t *testing.T) {
			t.Parallel()
			s := takenOver(t, kind)
			p := s.w.core().start()
			s.old.value, s.old.private = p.read(s.old.value, s.old.private)
			p.planDelete(s.old)
			s.now.value, s.now.private = p.read(s.now.value, s.now.private)
			now, errs := p.tryPlanBeside(s.now.value, s.now.private)
			if len(errs) > 0 {
				t.Fatalf("the plan of the new row failed: %q", errs)
			}
			s.warnsOfTheDelete(now)
			if now.state.Equal(s.now.value) {
				t.Fatal("the new row plans no change, so the apply wouldn't plan it again")
			}
			last := s.w.core().start()
			again, errs := last.tryPlanBeside(s.now.value, s.now.private)
			if len(errs) > 0 || !again.state.Equal(s.now.value) {
				t.Fatalf("the apply's own plan of the new row still has a change, or failed: %q", errs)
			}
			s.leaves(last.apply(t.Context(), s.old.value, last.planDelete(s.old)))
		})
		t.Run("no refresh, the new row first", func(t *testing.T) {
			t.Parallel()
			s := takenOver(t, kind)
			p := s.w.core().start()
			p.plan(s.now.value, s.now.private)
			old := p.planDelete(s.old)
			s.warnsOfTheDelete(old)
			// A row of an address that's gone keeps its planned private data.
			s.leaves(s.w.core().start().apply(t.Context(), s.old.value, old))
		})
	})
}

// A destroy of both rows deletes the object once, in every order of the two
// plans and the two deletes. again is a deposed old row, whose delete Terraform
// plans once more while it applies.
func TestADestroyOfTwoRowsDeletesTheirObjectOnce(t *testing.T) {
	t.Parallel()
	eachTakenOver(t, func(t *testing.T, kind string) {
		for i := range 16 {
			refresh, oldPlansFirst, oldGoesFirst, again := i&1 > 0, i&2 > 0, i&4 > 0, i&8 > 0
			t.Run(fmt.Sprintf("refresh=%t,oldPlansFirst=%t,oldGoesFirst=%t,again=%t", refresh, oldPlansFirst, oldGoesFirst, again), func(t *testing.T) {
				t.Parallel()
				s := takenOver(t, kind)
				p := s.w.core().start()
				if refresh {
					s.refreshes(p)
				}
				plans := map[*coreRow]protoPlan{}
				for _, row := range inOrder(oldPlansFirst, s.old, s.now) {
					plans[row] = p.planDelete(row)
				}
				last := s.w.core().start()
				for _, row := range inOrder(oldGoesFirst, s.old, s.now) {
					if again && row == s.old {
						plans[row] = last.planDelete(row)
					}
					if errs := diagnosticErrors(last.apply(t.Context(), row.value, plans[row]).diags); len(errs) > 0 {
						t.Fatalf("destroy failed: %q", errs)
					}
				}
				if uid := s.w.liveUID(); uid != "" {
					t.Errorf("destroy left %s behind", uid)
				}
				if got := s.w.sent(); got != "delete" {
					t.Errorf("sent %q, want one delete", got)
				}
			})
		}
	})
}

func TestSavedPlanKeepsAnObjectWithTwoTakeoverMarks(t *testing.T) {
	t.Parallel()
	s := takenOver(t, ownership.Subnet)
	var err error
	s.old.private, err = setPrivateValue(s.old.private, takenOverKey.name, "20250101T000000.000000000-older")
	if err != nil {
		t.Fatal(err)
	}
	s.w.command = "plan"
	planning := s.w.core().start()
	s.refreshes(planning)
	now, errs := planning.tryPlanBeside(s.now.value, s.now.private)
	if len(errs) > 0 || !now.state.Equal(s.now.value) {
		t.Fatalf("the current row should stay with no change: %v", errs)
	}
	plan := planning.planDelete(s.old)
	containsAll(t, "the saved plan's warning", strings.Join(plan.warnings, "\n"),
		"This plan drops the older of two addresses for one object", s.uid)

	s.w.command = "apply"
	applying := s.w.core().start()
	s.leaves(applying.apply(t.Context(), s.old.value, applying.planDelete(s.old)))

	s.w.command = "destroy"
	destroy := s.w.core().start().planDelete(s.now)
	s.w.p.forget()
	done := s.w.core().start().apply(t.Context(), s.now.value, destroy)
	if errs := diagnosticErrors(done.diags); len(errs) > 0 || !done.state.IsNull() {
		t.Fatalf("destroy without refresh failed: %v", errs)
	}
	if got := s.w.sent(); got != "delete" {
		t.Fatalf("sent %q, want one delete", got)
	}
}

func TestAPlanRefusesToDeleteWhatTheOlderRowKeeps(t *testing.T) {
	t.Parallel()
	eachTakenOver(t, func(t *testing.T, kind string) {
		for name, refresh := range map[string]bool{"serial refresh": true, "no refresh": false} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				s := takenOver(t, kind)
				p := s.w.core().start()
				if refresh {
					s.now.value, s.now.private = p.read(s.now.value, s.now.private)
				}
				p.planDelete(s.now)
				if refresh {
					s.old.value, s.old.private = p.read(s.old.value, s.old.private)
				}
				_, errs := p.tryPlanBeside(s.old.value, s.old.private)
				containsAll(t, "the refusal", strings.Join(errs, "\n"),
					"This plan would delete an object that this address keeps", s.w.at, s.uid,
					"terraform state rm '<address>'", "terraform apply", "terraform destroy -refresh=false")
				if got := s.w.sent(); got != "" {
					t.Errorf("the refused plan sent %q", got)
				}
			})
		}
	})
}

func inOrder(oldFirst bool, old, now *coreRow) []*coreRow {
	if oldFirst {
		return []*coreRow{old, now}
	}
	return []*coreRow{now, old}
}

// Two addresses of one configuration can hold one object after an import. A plan
// that changes neither warns, because Terraform makes the same plan before a
// destroy. A row that still gets its `adopt_uid` changes, so that one is refused.
func TestAPlanOfTwoRowsForOneObject(t *testing.T) {
	t.Parallel()
	const said = "Two addresses in state hold one object"
	eachTakenOver(t, func(t *testing.T, kind string) {
		for name, private := range map[string]bool{"recorded UID": true, "public UID alone": false} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				s := takenOver(t, kind)
				if !private {
					s.old.private, s.now.private = nil, nil
				}
				p := s.w.core().start()
				p.plan(s.old.value, s.old.private)
				planned, errs := p.tryPlanBeside(s.now.value, s.now.private)
				if takenOverKinds[kind] == ownership.UIDProof {
					containsAll(t, "the refusal", strings.Join(errs, "\n"), said, s.w.at, s.uid, "terraform state rm '<address>'", "terraform destroy -refresh=false")
					return
				}
				if len(errs) > 0 {
					t.Fatalf("a refusal would block a destroy: %v", errs)
				}
				containsAll(t, "the warning", strings.Join(planned.warnings, "\n"), said, s.w.at, s.uid, "terraform state rm '<address>'")
			})
		}
	})
}
