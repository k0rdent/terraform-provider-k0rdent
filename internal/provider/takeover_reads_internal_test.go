package provider

import (
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

// A takeover reads the object several times, and somebody can change it before
// each of these reads. It writes only while the object still has its token, and
// it saves only what it compared with the configuration.

// changedTakeover models a pending configuration change and a concurrent
// external change to the same object.
type changedTakeover struct {
	kind  string
	proof ownership.Proof
	// open is what the configuration has changed since the earlier run.
	open map[string]any
	// elsewhere is somebody else's change of a setting.
	elsewhere func(object map[string]any)
}

func rename(object map[string]any) { object["displayName"] = "somebody-elses" }

func changedTakeovers() []changedTakeover {
	renamed := map[string]any{nameDisplayName: "renamed"}
	return []changedTakeover{
		{kind: ownership.Cluster, proof: ownership.TokenProof, open: renamed, elsewhere: rename},
		{kind: ownership.Network, proof: ownership.TokenProof, open: renamed, elsewhere: rename},
		{kind: ownership.SecurityGroup, proof: ownership.TokenProof, open: renamed, elsewhere: rename},
		{kind: ownership.VPCPeering, proof: ownership.TokenProof, elsewhere: func(object map[string]any) {
			object["remoteVpc"] = ownedRegionPath + "/projects/other/networking/vpcs/another"
		}},
		{kind: ownership.Subnet, proof: ownership.TokenProof, elsewhere: func(object map[string]any) {
			object["prefixLength"] = 25
		}},
		{kind: ownership.FileStore, proof: ownership.DerivedProof, open: renamed, elsewhere: rename},
		{kind: ownership.Project, proof: ownership.DerivedProof, open: renamed, elsewhere: rename},
	}
}

// run applies a plan that saw the object as it was. change comes before the
// given read of the create, and 0 stands for never. An apply that ends before
// its change proves nothing, so that fails here.
func (c changedTakeover) run(t *testing.T, before int32, change func(w *ownedWorld)) (w *ownedWorld, done applied, reads int32) {
	t.Helper()
	w = start(t, c.kind, ownership.NoRow, ownership.Ready, c.proof)
	w.set(c.open)
	p := w.core().start()
	null := tftypes.NewValue(p.obj, nil)
	planned := p.plan(null, nil)
	var count atomic.Int32
	var changed atomic.Bool
	w.p.gate = func(path string) {
		if path == w.path() && count.Add(1) == before {
			change(w)
			changed.Store(true)
		}
	}
	done = p.apply(t.Context(), null, planned)
	w.p.openGate()
	if before > 0 && !changed.Load() {
		t.Fatalf("the change before read %d never came: the apply ended after %d reads with %q", before, count.Load(), diagnosticErrors(done.diags))
	}
	return w, done, count.Load()
}

// eachRead runs check with a change before every read that the takeover makes.
func (c changedTakeover) eachRead(t *testing.T, check func(t *testing.T, before int32)) {
	t.Helper()
	w, done, reads := c.run(t, 0, nil)
	if errs := diagnosticErrors(done.diags); len(errs) > 0 || w.boundTo(&coreRow{value: done.state}) != w.uid {
		t.Fatalf("the takeover without a change failed: %q", errs)
	}
	if reads < 2 {
		t.Fatalf("the takeover made %d reads", reads)
	}
	for before := int32(1); before <= reads; before++ {
		t.Run(fmt.Sprintf("before read %d", before), func(t *testing.T) {
			t.Parallel()
			check(t, before)
		})
	}
}

func TestATakeoverWritesOnlyWhileTheObjectHasItsToken(t *testing.T) {
	t.Parallel()
	for _, c := range changedTakeovers() {
		if c.proof != ownership.TokenProof {
			continue // An object without a tag shows only its ID and UID.
		}
		t.Run(c.kind, func(t *testing.T) {
			t.Parallel()
			c.eachRead(t, func(t *testing.T, before int32) {
				t.Helper()
				w, done, _ := c.run(t, before, func(w *ownedWorld) {
					w.p.forget()
					w.p.showAs(w.uid, func(o map[string]any) { o["tags"] = map[string]any{createTokenTag(): foreignToken} })
				})
				if got := w.sent(); got != "" {
					t.Errorf("sent %q after the object had another token", got)
				}
				if len(diagnosticErrors(done.diags)) == 0 || !done.state.IsNull() {
					t.Errorf("want an error and no row, got %q and %s", diagnosticErrors(done.diags), done.state)
				}
			})
		})
	}
}

// TestATakeoverSavesOnlyWhatItCompared checks for pending changes after a
// successful takeover.
func TestATakeoverSavesOnlyWhatItCompared(t *testing.T) {
	t.Parallel()
	for _, c := range changedTakeovers() {
		t.Run(c.kind, func(t *testing.T) {
			t.Parallel()
			c.eachRead(t, func(t *testing.T, before int32) {
				t.Helper()
				w, done, _ := c.run(t, before, func(w *ownedWorld) { w.p.showAs(w.uid, c.elsewhere) })
				errs := diagnosticErrors(done.diags)
				if len(errs) > 0 {
					if !done.state.IsNull() {
						t.Errorf("the takeover failed with %q and left a row that Terraform taints", errs)
					}
					return
				}
				// Any remaining difference would appear in the next plan.
				w.row = &coreRow{value: done.state, private: done.private}
				w.settled()
			})
		})
	}
}

// A project has no update to wait for, so its row comes from the update's answer.
func TestAProjectTakeoverComparesTheAnswerToItsUpdate(t *testing.T) {
	t.Parallel()
	w := start(t, ownership.Project, ownership.NoRow, ownership.Ready, ownership.DerivedProof)
	w.set(map[string]any{nameDisplayName: "renamed"})
	w.p.updated = rename
	done := w.apply()
	if len(done.applyErrs) == 0 || w.row != nil {
		t.Fatalf("want an error and no row, got %q and %+v", done.applyErrs, w.row)
	}
	w.keeps(w.uid)
	w.p.updated = nil
	w.applies()
	w.settled()
	w.keeps(w.uid)
}

// TestATakeoverSavesNoRowOfAnObjectThatGoesAway checks that the provider saves
// no row if deletion starts during takeover. Terraform would taint a row
// returned with the error.
func TestATakeoverSavesNoRowOfAnObjectThatGoesAway(t *testing.T) {
	t.Parallel()
	for _, c := range changedTakeovers() {
		if c.kind == ownership.Project {
			continue // It reports no state.
		}
		t.Run(c.kind, func(t *testing.T) {
			t.Parallel()
			c.eachRead(t, func(t *testing.T, before int32) {
				t.Helper()
				limit := "2m"
				if before == 1 {
					limit = "15s" // Wait for deletion to free the name.
				}
				c := c
				c.open = mergedBody(map[string]any{nameTimeouts: map[string]any{"create": limit}}, c.open)
				w, done, _ := c.run(t, before, func(w *ownedWorld) {
					w.p.forget()
					w.p.showAs(w.uid, func(o map[string]any) { o["state"] = stateDeleting })
				})
				if len(diagnosticErrors(done.diags)) == 0 || !done.state.IsNull() {
					t.Errorf("want an error and no row, got %q and %s", diagnosticErrors(done.diags), done.state)
				}
				if got := w.sent(); got != "" {
					t.Errorf("sent %q to an object that goes away", got)
				}
			})
		})
	}
}
