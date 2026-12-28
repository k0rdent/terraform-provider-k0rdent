package provider

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

// A rename without a `moved` block plans a delete at the old address and a
// create with the same token at the new address. Terraform can run both
// concurrently. The provider doesn't serialize them, so the tests start the
// delete at each step of the takeover.

// renameRun is such a plan, whose apply is under way in one provider process.
type renameRun struct {
	w              *ownedWorld
	uid            string
	old            *coreRow
	p              *protocolRun
	drops, creates protoPlan
	// moments counts the points where the test can interrupt the last create.
	moments int32
	marks   *takeovers // The applying process's own record.
}

// neverUpdated are the kinds whose name the API can't change after the create.
// A webhook subscription has none, and its takeover always sends the secret.
var neverUpdated = []string{ownership.Subnet, ownership.VPCPeering, ownership.Webhook}

// refuseReads answers every read of the object with a 403.
func (r *renameRun) refuseReads() {
	if r.w.cell.Kind.Name == ownership.Webhook {
		r.w.p.refuseReadsOf(r.w.readPath())
		return
	}
	r.w.p.refuseReadsOf(r.w.at)
}

func newRenameRun(t *testing.T, kind string) *renameRun {
	t.Helper()
	w := madeEarlier(t, kind)
	r := &renameRun{w: w, uid: w.boundTo(w.row), old: w.row}
	if !slices.Contains(neverUpdated, kind) {
		w.set(map[string]any{nameDisplayName: "a new name"}) // The takeover has a change to send.
	}
	plan := w.core().start()
	r.old.value, r.old.private = plan.read(r.old.value, r.old.private)
	r.drops = plan.planDelete(r.old)
	created, errs := plan.tryPlanBeside(tftypes.NewValue(plan.obj, nil), nil)
	if len(errs) > 0 {
		t.Fatalf("the plan of the new address failed: %q", errs)
	}
	r.creates = created
	applying := w.provider()
	r.p, r.marks = startAs(w, applying), &applying.takeovers
	w.p.forget()
	return r
}

// startAs starts a run in a provider process whose own records the test reads.
func startAs(w *ownedWorld, p *quickProvider) *protocolRun {
	run := newProtocolRunWithProviderWrapper(w.t, w.p.url, w.kind.suffix, nil, nil, p, nil)
	run.config = tfValue(w.t, "", run.obj, w.configNow())
	w.giveDefaults(run)
	return run
}

// create runs the create at the new address. Each request has two test points,
// one before the platform receives it and one before the provider receives the
// response. The parameter at selects the point where the test pauses the
// create to run meanwhile.
func (r *renameRun) create(at int32, meanwhile func()) applied {
	r.w.t.Helper()
	var seen atomic.Int32
	r.w.p.passing = func() {
		if seen.Add(1) == at {
			meanwhile()
		}
	}
	done := r.p.apply(r.w.t.Context(), tftypes.NewValue(r.p.obj, nil), r.creates)
	r.w.p.passing = nil
	if r.moments = seen.Load(); r.moments < at {
		r.w.t.Fatalf("the create had %d moments, so moment %d never came", r.moments, at)
	}
	return done
}

func (r *renameRun) delete() applied {
	return r.deleteWithin(r.w.t.Context())
}

func (r *renameRun) deleteWithin(ctx context.Context) applied {
	return r.p.apply(ctx, r.old.value, r.drops)
}

// deleteOutOfTime is a delete that has no time left to wait for a takeover.
func (r *renameRun) deleteOutOfTime() applied {
	ctx, cancel := context.WithCancel(r.w.t.Context())
	defer cancel()
	if r.takingOver() {
		cancel()
	}
	return r.deleteWithin(ctx)
}

func (r *renameRun) takingOver() bool { return r.marks.underWay(r.uid) != nil }

// deleteBeside starts the delete and lets the create go on if a takeover is
// under way. Otherwise it runs the delete to its end. The function it returns
// waits for the delete and says how it ended.
func (r *renameRun) deleteBeside() func() applied {
	if !r.takingOver() {
		dropped := r.delete()
		return func() applied { return dropped }
	}
	ended := make(chan applied, 1)
	go func() { ended <- r.delete() }()
	select {
	case early := <-ended:
		r.w.t.Errorf("the delete didn't wait for the takeover: %q", diagnosticErrors(early.diags))
		ended <- early
	case <-time.After(20 * time.Millisecond):
	}
	return func() applied { return <-ended }
}

// momentsOfATakeover counts the points at which the test can start a
// concurrent delete.
func momentsOfATakeover(t *testing.T, kind string) int32 {
	t.Helper()
	r := newRenameRun(t, kind)
	if errs := diagnosticErrors(r.create(0, nil).diags); len(errs) > 0 {
		t.Fatalf("the takeover failed: %q", errs)
	}
	r.w.keeps(r.uid)
	return r.moments
}

// eachMoment runs one subtest for each moment of a takeover, and hands what
// they returned to check, in order.
func eachMoment(t *testing.T, run func(t *testing.T, kind string, at int32) bool, check func(t *testing.T, got []bool)) {
	t.Helper()
	eachTakenOver(t, func(t *testing.T, kind string) {
		got := make([]bool, momentsOfATakeover(t, kind))
		t.Cleanup(func() {
			if !t.Failed() {
				check(t, got)
			}
		})
		for i := range got {
			t.Run(fmt.Sprintf("moment %d", i+1), func(t *testing.T) {
				t.Parallel()
				got[i] = run(t, kind, int32(i+1))
			})
		}
	})
}

// TestADeleteWaitsForATakeover starts deletion at different points in a
// takeover. Once the takeover holds the object, the delete waits for its end,
// then drops the old row without sending a request. No second row is left for a
// later run to misjudge.
func TestADeleteWaitsForATakeover(t *testing.T) {
	t.Parallel()
	eachMoment(t, func(t *testing.T, kind string, at int32) bool {
		t.Helper()
		r := newRenameRun(t, kind)
		var waited bool
		var ended func() applied
		created := r.create(at, func() { waited, ended = r.takingOver(), r.deleteBeside() })
		dropped := ended()
		if errs := diagnosticErrors(dropped.diags); len(errs) > 0 {
			t.Fatalf("the delete failed: %q", errs)
		}
		if !waited {
			r.deletedFirst(created)
			return false
		}
		if errs := diagnosticErrors(created.diags); len(errs) > 0 || !dropped.state.IsNull() {
			t.Fatalf("the takeover ended with %q, and the old row is %v", errs, dropped.state)
		}
		if strings.Contains(r.w.sent(), "delete") {
			t.Errorf("sent %q", r.w.sent())
		}
		r.w.keeps(r.uid)
		return true
	}, anyMoment("a delete met a takeover"))
}

// TestADeleteDuringATakeover starts deletion at different points in a
// takeover, with no time left to wait. Once the takeover holds the object,
// deletion must retain the old row without sending a request. The next apply
// removes that row.
func TestADeleteDuringATakeover(t *testing.T) {
	t.Parallel()
	eachMoment(t, func(t *testing.T, kind string, at int32) bool {
		t.Helper()
		r := newRenameRun(t, kind)
		var dropped applied
		created := r.create(at, func() { dropped = r.deleteOutOfTime() })
		refused := strings.Join(diagnosticErrors(dropped.diags), "\n")
		if refused == "" {
			r.deletedFirst(created)
			return false
		}
		containsAll(t, "the refusal", refused, "taking it over", "another address", "Nothing was deleted", "stays in state", "Apply again", "`moved`")
		if errs := diagnosticErrors(created.diags); len(errs) > 0 {
			t.Fatalf("the takeover failed: %q", errs)
		}
		if strings.Contains(r.w.sent(), "delete") {
			t.Errorf("sent %q", r.w.sent())
		}
		r.w.keeps(r.uid)
		r.nextApplyDropsTheOldRow(dropped, created)
		return true
	}, func(t *testing.T, refused []bool) {
		t.Helper()
		// The provider can still send the delete until the create finds and
		// holds the object. It rejects deletes for the rest of the takeover.
		begun := slices.Index(refused, true)
		if begun < 1 || slices.Contains(refused[begun:], false) {
			t.Errorf("want deletes that go out first and are refused from one moment on, got %v", refused)
		}
	})
}

// deletedFirst checks a create that found nothing to take over any more. It
// makes a new object, or it fails without a row and the next apply makes one.
func (r *renameRun) deletedFirst(created applied) {
	t := r.w.t
	t.Helper()
	r.w.row = nil
	if errs := diagnosticErrors(created.diags); len(errs) == 0 {
		r.w.row = &coreRow{value: created.state, private: created.private}
	} else if got := r.w.sent(); got != "delete" || !created.state.IsNull() {
		t.Fatalf("a create that failed with %q sent %q and left %v", errs, got, created.state)
	}
	if got := r.w.liveUID(); got == r.uid {
		t.Fatalf("the delete left %s", got)
	}
	if r.w.row == nil {
		r.w.createsAnother()
	}
	r.w.settled()
}

// nextApplyDropsTheOldRow checks that a delete without refresh fails safely
// and that a subsequent apply with refresh drops only the old row.
func (r *renameRun) nextApplyDropsTheOldRow(dropped, created applied) {
	t := r.w.t
	t.Helper()
	s := twoRows{w: r.w, uid: r.uid, old: &coreRow{value: r.old.value, private: dropped.private}, now: &coreRow{value: created.state, private: created.private}}
	r.w.p.forget()
	blind := r.w.core().start().planDelete(s.old)
	last := r.w.core().start().apply(t.Context(), s.old.value, blind)
	containsAll(t, "the delete without a refresh", strings.Join(diagnosticErrors(last.diags), "\n"), "without `-refresh=false`")
	r.w.keeps(r.uid)
	p := r.w.core().start()
	s.refreshes(p)
	drops := p.planDelete(s.old)
	if _, errs := p.tryPlanBeside(s.now.value, s.now.private); len(errs) > 0 {
		t.Fatalf("the next plan failed: %q", errs)
	}
	s.leaves(r.w.core().start().apply(t.Context(), s.old.value, drops))
}

func anyMoment(what string) func(t *testing.T, got []bool) {
	return func(t *testing.T, got []bool) {
		t.Helper()
		if !slices.Contains(got, true) {
			t.Errorf("%s at none of %d moments", what, len(got))
		}
	}
}

// TestADeleteDuringATakeoverThatFails checks that a failed takeover leaves the
// old row in state and releases its claim so the same process can
// delete the object later.
func TestADeleteDuringATakeoverThatFails(t *testing.T) {
	t.Parallel()
	eachMoment(t, func(t *testing.T, kind string, at int32) bool {
		t.Helper()
		r := newRenameRun(t, kind)
		var ended func() applied
		created := r.create(at, func() {
			ended = r.deleteBeside()
			r.refuseReads()
		})
		dropped := ended()
		r.w.p.allowReads()
		if len(diagnosticErrors(dropped.diags)) == 0 && r.w.sent() == "delete" {
			return false // The delete came first, and the object is gone.
		}
		r.w.keeps(r.uid)
		if !created.state.IsNull() {
			return false // The takeover had read all it needs.
		}
		if dropped.state.IsNull() {
			t.Fatalf("the takeover ended with %q, and the delete dropped the row of %s: %q",
				diagnosticErrors(created.diags), r.uid, warningsOf(dropped.diags))
		}
		// On a busy machine the delete can start after the takeover has failed.
		// Its own read is then refused.
		if refused := strings.Join(diagnosticErrors(dropped.diags), "\n"); strings.Contains(refused, "moving to another address") {
			containsAll(t, "the refusal", refused, "that create failed", "Nothing was deleted", "stays in state")
		}
		r.goesOutNow()
		return true
	}, anyMoment("a delete met a takeover that failed"))
}

func (r *renameRun) goesOutNow() {
	r.w.t.Helper()
	if errs := diagnosticErrors(r.delete().diags); len(errs) > 0 {
		r.w.t.Fatalf("the later delete failed: %q", errs)
	}
	if uid := r.w.liveUID(); uid != "" {
		r.w.t.Errorf("the later delete left %s behind", uid)
	}
}

// With create_before_destroy, a tainted row's create runs to its end first. If
// it failed, Terraform keeps the tainted row, and a later delete of it has to go
// out, because no other row has the object. That delete gets no private data.
func TestATaintedRowsDeleteAfterATakeoverThatFailed(t *testing.T) {
	t.Parallel()
	eachMoment(t, func(t *testing.T, kind string, at int32) bool {
		t.Helper()
		r := newRenameRun(t, kind)
		r.drops.private = nil
		created := r.create(at, r.refuseReads)
		r.w.p.allowReads()
		r.w.keeps(r.uid)
		if !created.state.IsNull() {
			dropped := r.delete()
			if errs := diagnosticErrors(dropped.diags); len(errs) > 0 || !dropped.state.IsNull() {
				t.Fatalf("the old row stayed beside the new one: %q", errs)
			}
			r.w.keeps(r.uid)
			return false
		}
		r.goesOutNow()
		return true
	}, anyMoment("the takeover failed"))
}
