package provider

import (
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

// A row belongs to one UID, and an apply reads the object several times. Here
// somebody else's object has the name from one of these reads on. The apply
// must not send that object anything, whichever read is the first to show it.

// heldWrite is a command that writes to the object of a row.
type heldWrite struct {
	name, kind string
	row        ownership.Row
	live       ownership.Live
	// change is what an update has to send. A delete has none.
	change map[string]any
	// writes are what the command sends without a swap.
	writes string
}

func heldWrites() []heldWrite {
	renamed := map[string]any{nameDisplayName: "renamed"}
	ready := func(kind, name, writes string, change map[string]any) heldWrite {
		return heldWrite{name: name, kind: kind, row: ownership.ReadyRow, live: ownership.Ready, change: change, writes: writes}
	}
	out := []heldWrite{
		ready(ownership.Cluster, "metadata", "update", renamed),
		ready(ownership.Cluster, "metadata and nodes", "update, scale", map[string]any{
			nameDisplayName: "renamed", nameNodePool: workerPool(3)[nameNodePool],
		}),
		ready(ownership.Network, "metadata", "update", renamed),
		ready(ownership.SecurityGroup, "metadata", "update", renamed),
		ready(ownership.VPCSecurityGroups, "groups", "bind", map[string]any{nameSecurityGroups: []any{"guard", othersGroup}}),
		ready(ownership.VPCSecurityGroups, "destroy", "bind", nil),
		// A new binding has no row yet, but its plan showed the UID of the VPC.
		{
			name: "create", kind: ownership.VPCSecurityGroups, row: ownership.NoRow, live: ownership.Ready,
			change: map[string]any{}, writes: "bind",
		},
		{
			name: "destroy while it's created", kind: ownership.Cluster, row: ownership.UnfinishedRow, live: ownership.Creating,
			writes: "delete, cancel, delete",
		},
	}
	for _, kind := range []string{ownership.Cluster, ownership.Network, ownership.Subnet, ownership.SecurityGroup} {
		out = append(out, ready(kind, "destroy", "delete", nil),
			// It only waits for the create that an earlier run left unfinished.
			heldWrite{name: "resume", kind: kind, row: ownership.UnfinishedRow, live: ownership.Creating, change: map[string]any{}})
	}
	return out
}

// planned is the world of the command, with its plan and the row it's for.
func (c heldWrite) planned(t *testing.T) (*ownedWorld, tftypes.Value, protoPlan) {
	t.Helper()
	w := start(t, c.kind, c.row, c.live, ownership.NoProof)
	planner := w.core().start()
	prior, private := w.row.prior(planner.obj)
	if c.change == nil {
		return w, prior, planner.planDelete(w.row)
	}
	w.set(c.change)
	return w, prior, w.core().start().plan(prior, private)
}

// run applies a plan that saw the object of the row. swap comes before the
// given read of the apply, and 0 stands for never.
func (c heldWrite) run(t *testing.T, before int32, swap func(w *ownedWorld)) (w *ownedWorld, done applied, reads int32) {
	t.Helper()
	w, prior, planned := c.planned(t)
	applier := w.core().start()
	var count atomic.Int32
	w.p.gate = func(path string) {
		if path == w.path() && count.Add(1) == before {
			w.p.forget()
			swap(w)
		}
	}
	w.p.forget()
	done = applier.apply(t.Context(), prior, planned)
	return w, done, count.Load()
}

// swaps are what reads show of the object that has the name now.
func swaps() map[string]func(object map[string]any) {
	return map[string]func(object map[string]any){
		"another UID": func(object map[string]any) { object["uid"] = foreignUID },
		"no UID":      func(object map[string]any) { delete(object, "uid") },
	}
}

func TestAWriteGoesOnlyToTheObjectOfTheRow(t *testing.T) {
	t.Parallel()
	for _, c := range heldWrites() {
		t.Run(c.kind+"/"+c.name, func(t *testing.T) {
			t.Parallel()
			w, done, reads := c.run(t, 0, nil)
			if errs := diagnosticErrors(done.diags); len(errs) > 0 || w.sent() != c.writes {
				t.Fatalf("without a swap it sent %q, want %q: %q", w.sent(), c.writes, errs)
			}
			for shown, swap := range swaps() {
				for before := int32(1); before <= reads; before++ {
					t.Run(fmt.Sprintf("%s from read %d", shown, before), func(t *testing.T) {
						t.Parallel()
						w, done, _ := c.run(t, before, func(w *ownedWorld) { w.p.showAs(w.uid, swap) })
						if got := w.sent(); got != "" {
							t.Errorf("sent %q to an object that isn't the row's", got)
						}
						if !done.state.IsNull() && w.boundTo(&coreRow{value: done.state}) == foreignUID {
							t.Error("the row is bound to the other object now")
						}
						if c.writes == "" && shown == "another UID" && len(diagnosticErrors(done.diags)) == 0 {
							t.Error("the apply took the other object for the one it waits for")
						}
					})
				}
			}
		})
	}
}

// creates applies the plan of a create. swap comes before the given read that
// follows the create, and 0 stands for never. It returns the UID that the
// platform gave the object.
func creates(t *testing.T, kind string, before int32, swap func(object map[string]any)) (w *ownedWorld, done applied, uid string, reads int32) {
	t.Helper()
	live, proof := ownership.Absent, ownership.TokenProof
	if kind == ownership.VPCSecurityGroups {
		live, proof = ownership.Ready, ownership.NoProof
	}
	w = start(t, kind, ownership.NoRow, live, proof)
	planner := w.core().start()
	null := tftypes.NewValue(planner.obj, nil)
	planned := planner.plan(null, nil)
	applier := w.core().start()
	var count atomic.Int32
	w.p.gate = func(path string) {
		if path != w.path() || count.Load() == 0 && w.sent() == "" {
			return
		}
		if count.Add(1) == before {
			uid = w.liveUID()
			w.p.forget()
			w.p.showAs(uid, swap)
		}
	}
	w.p.forget()
	done = applier.apply(t.Context(), null, planned)
	return w, done, uid, count.Load()
}

// A create knows the UID of what it made from the platform's answer. No later
// read may bind the new row to another object.
func TestACreateBindsOnlyTheObjectItMade(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{
		ownership.Cluster, ownership.Network, ownership.Subnet, ownership.SecurityGroup, ownership.VPCSecurityGroups,
	} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			w, done, _, reads := creates(t, kind, 0, nil)
			if errs := diagnosticErrors(done.diags); len(errs) > 0 || w.boundTo(&coreRow{value: done.state}) != w.liveUID() {
				t.Fatalf("the create without a swap failed: %q", errs)
			}
			for shown, swap := range swaps() {
				for before := int32(1); before <= reads; before++ {
					t.Run(fmt.Sprintf("%s from read %d", shown, before), func(t *testing.T) {
						t.Parallel()
						w, done, made, _ := creates(t, kind, before, swap)
						if got := w.sent(); got != "" {
							t.Errorf("sent %q to an object that this run didn't make", got)
						}
						if done.state.IsNull() {
							if len(diagnosticErrors(done.diags)) == 0 {
								t.Error("the create ended without a row and without an error")
							}
							return
						}
						// A failed create may keep a row without a UID. Terraform taints it.
						bound := w.boundTo(&coreRow{value: done.state})
						if bound != made && (bound != "" || len(diagnosticErrors(done.diags)) == 0) {
							t.Errorf("the row is bound to %q, want %q, which this run made: %q", bound, made, diagnosticErrors(done.diags))
						}
					})
				}
			}
		})
	}
}

// A row can lose its private data, as in a tainted replacement. Then its `uid`
// attribute is what a refresh compares.
func TestARefreshWithoutPrivateDataDropsTheRowOfAnotherObject(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{
		ownership.Cluster, ownership.Network, ownership.Subnet, ownership.SecurityGroup, ownership.VPCSecurityGroups,
	} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			for live, dropped := range map[ownership.Live]bool{ownership.Ready: false, ownership.Another: true} {
				w := start(t, kind, ownership.ReadyRow, live, ownership.NoProof)
				w.row.private = nil
				done := w.core().refreshOnly(w.row)
				if done.failed() || (done.row == nil) != dropped {
					t.Errorf("%s: want dropped=%t, got the row %+v and %q", live, dropped, done.row, done.planErrs)
				}
			}
		})
	}
}
