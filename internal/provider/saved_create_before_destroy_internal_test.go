package provider

import (
	"context"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// A tainted object that is replaced with create_before_destroy keeps its token
// and ID, and the plan can't see the old row. The new row takes over the object
// that the old row then deletes. The next apply has to notice and create it
// again.
func TestSavedCreateBeforeDestroyClaimLifecycle(t *testing.T) {
	for _, kind := range []string{tagLossNetwork, "security group"} {
		t.Run(kind, func(t *testing.T) {
			k := pendingKinds()[kind]
			config := k.plan(t, k.build(&Meta{}))
			scope := derivedIDScope{clusterTarget{region: "test", project: "elsewhere"}, resumableKinds[kind]}
			const token = "saved-create-before-destroy"
			id := scope.derive(token)
			delete(config, "id")
			config[createTokenAttribute] = str(token)

			body := maps.Clone(k.body)
			collection := "security-groups"
			if kind == tagLossNetwork {
				collection = "networks"
			}
			body["id"] = id
			body["selfLink"] = "/v1/regions/test/projects/elsewhere/networking/" + collection + "/" + id
			platform := &slowPlatform{t: t, id: id, body: body, createState: "active"}
			platform.answer = func(req *http.Request, _ map[string]any) {
				if req.Method == http.MethodDelete {
					platform.reap()
				}
			}
			server := httptest.NewServer(withProjectHostingRegion(platform.handler()))
			t.Cleanup(server.Close)

			firstRun := newProtocolRun(t, server.URL, scope.resourceType, config, nil)
			secondRun := newProtocolRun(t, server.URL, scope.resourceType, config, nil)
			null := tftypes.NewValue(firstRun.obj, nil)
			created := firstRun.apply(t.Context(), null, firstRun.plan(null, nil))
			if errs := diagnosticErrors(created.diags); len(errs) != 0 || created.state.IsNull() {
				t.Fatalf("initial create: %s", protoDiagText(created.diags))
			}
			oldUID := recoveryValue(t, created.state, "uid")
			if !oldUID.IsKnown() || oldUID.IsNull() {
				t.Fatal("initial create didn't record its UID")
			}

			// A fresh provider knows nothing of the process that saved this
			// create plan.
			saved := secondRun.plan(null, nil)
			claimed := secondRun.apply(context.Background(), null, saved)
			if errs := diagnosticErrors(claimed.diags); len(errs) != 0 || claimed.state.IsNull() {
				t.Fatalf("saved-plan claim: %s", protoDiagText(claimed.diags))
			}
			if got := recoveryValue(t, claimed.state, "uid"); !got.Equal(oldUID) {
				t.Errorf("claim changed the UID from %v to %v", oldUID, got)
			}
			if posts := platform.sent(http.MethodPost, ""); posts != 1 {
				t.Errorf("claim sent another create: total POSTs = %d, want 1", posts)
			}

			// Terraform gives the delete half of a tainted replacement no prior
			// private data. The UID in its old state is the object's, and this
			// process has just taken that object over for the new row.
			deposed := secondRun.destroy(created.state, nil)
			if errs := diagnosticErrors(deposed.diags); len(errs) != 0 || !deposed.state.IsNull() {
				t.Fatalf("old-row cleanup: %s", protoDiagText(deposed.diags))
			}
			if deletes := platform.sent(http.MethodDelete, ""); deletes != 0 {
				t.Fatalf("old-row cleanup sent %d DELETEs, want none", deletes)
			}
			containsAll(t, "the old row's delete", strings.Join(warningsOf(deposed.diags), "\n"), "The replacement adopted the same object", id)

			// The object still exists, and the next plan shows no changes.
			thirdRun := newProtocolRun(t, server.URL, scope.resourceType, config, nil)
			kept, private := thirdRun.read(claimed.state, claimed.private)
			if got := recoveryValue(t, kept, "uid"); !got.Equal(oldUID) {
				t.Fatalf("the refresh after the cleanup found the UID %v, want %v", got, oldUID)
			}
			if next := thirdRun.plan(kept, private); !next.state.Equal(kept) || len(next.replace) != 0 {
				t.Errorf("the next plan isn't empty: %v, replaces %v", next.state, next.replace)
			}

			// The new row still deletes the object, and another create makes a new one.
			gone := thirdRun.destroy(kept, private)
			if errs := diagnosticErrors(gone.diags); len(errs) != 0 || !gone.state.IsNull() {
				t.Fatalf("destroy: %s", protoDiagText(gone.diags))
			}
			if deletes := platform.sent(http.MethodDelete, ""); deletes != 1 {
				t.Fatalf("destroy sent %d DELETEs, want 1", deletes)
			}
			if after, _ := thirdRun.read(kept, private); !after.IsNull() {
				t.Fatal("the refresh kept a row for the deleted object")
			}
			again := thirdRun.apply(t.Context(), null, thirdRun.plan(null, nil))
			if errs := diagnosticErrors(again.diags); len(errs) != 0 || again.state.IsNull() {
				t.Fatalf("the next apply: %s", protoDiagText(again.diags))
			}
			if posts := platform.sent(http.MethodPost, ""); posts != 2 {
				t.Errorf("the next apply left %d creates in total, want 2", posts)
			}
		})
	}
}
