package provider

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

// disturbance overrides the response to one cluster read.
type disturbance struct {
	name string
	// status is the error the read fails with.
	status int
	// edit changes the cluster that the read shows.
	edit func(object map[string]any)
	// stays is set for a change that later reads show as well.
	stays bool
}

func disturbances() []disturbance {
	set := func(field string, value any) func(map[string]any) {
		return func(object map[string]any) { object[field] = value }
	}
	return []disturbance{
		{name: "refused", status: http.StatusForbidden},
		{name: "gone", status: http.StatusNotFound},
		{name: "another cluster", edit: set("uid", otherDeleteUID)},
		{name: "no UID", edit: func(object map[string]any) { delete(object, "uid") }},
		{name: "no token", edit: set("tags", map[string]any{})},
		{name: "another token", edit: set("tags", map[string]any{createTokenTag(): foreignToken})},
		{name: "updating", edit: set("state", updatingState)},
		{name: "failed", edit: set("state", failedState)},
		{name: "another name", edit: rename, stays: true},
		{name: "other groups", edit: set("securityGroups", []any{"guard"}), stays: true},
	}
}

// clusterTakeover is a takeover of a cluster whose reads can be disturbed.
type clusterTakeover struct {
	proof ownership.Proof
	// had and now hold the previous and current settings. now excludes the
	// proof of ownership.
	had, now map[string]any
}

// run disturbs the given read of the create, and 0 stands for none. A change
// that stays goes on until the provider's next update.
func (c clusterTakeover) run(t *testing.T, d disturbance, disturbed int32) (w *ownedWorld, done applied, reads int32) {
	t.Helper()
	w = foundAgain(t, ownership.Cluster, c.proof, c.had, c.now)
	w.set(map[string]any{nameSecurityGroups: []any{}})
	if c.proof == ownership.NoProof {
		w.p.must(http.MethodPatch, w.path(), map[string]any{"tags": map[string]any{}})
	}
	p := w.core().start()
	null := tftypes.NewValue(p.obj, nil)
	planned := p.plan(null, nil)
	var count atomic.Int32
	now := func() bool {
		n := count.Load()
		return n == disturbed || d.stays && (n > disturbed || n < 0)
	}
	w.p.gate = func(path string) {
		if path != w.path() || count.Add(1) != disturbed || d.edit == nil {
			return
		}
		w.p.showAs(w.uid, func(object map[string]any) {
			if now() {
				d.edit(object)
			}
		})
	}
	w.p.failing = func(path string) int {
		if path == w.path() && now() {
			return d.status
		}
		return 0
	}
	done = p.apply(t.Context(), null, planned)
	w.p.gate, w.p.failing = nil, nil
	reads = count.Swap(-1)
	return w, done, reads
}

func saysHowToGoOn(said string) bool {
	return slices.ContainsFunc([]string{
		"Apply again", "apply again", "Plan again", "plan again", "choose another `id`", "Check that the provider's credential",
	}, func(advice string) bool { return strings.Contains(said, advice) })
}

// check verifies one of two outcomes. Either the takeover failed, saved
// nothing, and can be retried, or it saved the cluster it validated.
func (c clusterTakeover) check(t *testing.T, d disturbance, disturbed int32) {
	t.Helper()
	w, done, _ := c.run(t, d, disturbed)
	if errs := diagnosticErrors(done.diags); len(errs) > 0 {
		if !done.state.IsNull() {
			t.Fatalf("the takeover failed with %q and left a row that Terraform taints", errs)
		}
		if said := protoDiagText(done.diags); !saysHowToGoOn(said) {
			t.Errorf("the error doesn't say how to go on: %s", said)
		}
		w.applies()
	} else {
		w.row = &coreRow{value: done.state, private: done.private}
		if state := rowText(t, w.row, nameState); state != settledState {
			t.Errorf("the takeover saved a cluster that reads %q", state)
		}
	}
	w.keeps(w.uid)
	w.settled()
}

// TestAClusterTakeoverSavesOnlyACheckedCluster checks that takeover saves the
// cluster it validated on the final read. Any read, even after the token
// write, can fail or return a different cluster or settings.
func TestAClusterTakeoverSavesOnlyACheckedCluster(t *testing.T) {
	t.Parallel()
	named, both := map[string]any{nameDisplayName: "renamed"}, map[string]any{createTokenAttribute: ownedToken, nameDisplayName: "renamed"}
	for name, c := range map[string]clusterTakeover{
		"by token":                                {proof: ownership.TokenProof, now: named},
		"by adopt_uid, writes a token":            {proof: ownership.NoProof, had: named, now: both},
		"by adopt_uid, writes a name and a token": {proof: ownership.NoProof, now: both},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w, done, reads := c.run(t, disturbance{}, 0)
			if errs := diagnosticErrors(done.diags); len(errs) > 0 || reads < 2 || !strings.HasPrefix(w.sent(), "update") {
				t.Fatalf("the undisturbed takeover made %d reads and sent %q: %q", reads, w.sent(), errs)
			}
			for _, d := range disturbances() {
				for n := int32(1); n <= reads; n++ {
					t.Run(fmt.Sprintf("%s at read %d of %d", d.name, n, reads), func(t *testing.T) {
						t.Parallel()
						c.check(t, d, n)
					})
				}
			}
		})
	}
}
