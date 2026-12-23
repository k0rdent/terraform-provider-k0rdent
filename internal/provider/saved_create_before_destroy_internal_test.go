package provider

import (
	"context"
	"maps"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// A saved create-before-destroy plan claims the object under its derived ID.
// The tainted old row has no private data, so its UID and receipt digest must
// be enough to leave the newly claimed object alone. The new row must remain
// able to destroy it.
func TestSavedCreateBeforeDestroyClaimLifecycle(t *testing.T) {
	for _, kind := range []string{scopedReceiptNetwork, "security group"} {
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
			if kind == scopedReceiptNetwork {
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
			oldDigest := recoveryValue(t, created.state, receiptDigestAttribute)
			if !oldUID.IsKnown() || oldUID.IsNull() || !oldDigest.IsKnown() || oldDigest.IsNull() {
				t.Fatal("initial create didn't record its UID and create receipt digest")
			}

			// A fresh provider has no held-row or reservation evidence from the
			// process that saved this create plan.
			saved := secondRun.plan(null, nil)
			claimed := secondRun.apply(context.Background(), null, saved)
			if errs := diagnosticErrors(claimed.diags); len(errs) != 0 || claimed.state.IsNull() {
				t.Fatalf("saved-plan claim: %s", protoDiagText(claimed.diags))
			}
			if got := recoveryValue(t, claimed.state, "uid"); !got.Equal(oldUID) {
				t.Errorf("claim changed the UID from %v to %v", oldUID, got)
			}
			newDigest := recoveryValue(t, claimed.state, receiptDigestAttribute)
			if !newDigest.IsKnown() || newDigest.IsNull() {
				t.Fatal("claim didn't record a create receipt digest")
			}
			if newDigest.Equal(oldDigest) {
				t.Error("claim retained the old create receipt digest")
			}
			if posts := platform.sent(http.MethodPost, ""); posts != 1 {
				t.Errorf("claim sent another create: total POSTs = %d, want 1", posts)
			}

			// Terraform gives the delete half of a tainted replacement no prior
			// private data. Its old state attributes still identify the old receipt.
			deposed := firstRun.destroy(created.state, nil)
			if errs := diagnosticErrors(deposed.diags); len(errs) != 0 || !deposed.state.IsNull() {
				t.Fatalf("old-row cleanup: %s", protoDiagText(deposed.diags))
			}
			if deletes := platform.sent(http.MethodDelete, ""); deletes != 0 {
				t.Fatalf("old-row cleanup sent %d DELETEs, want 0", deletes)
			}

			removed := secondRun.destroy(claimed.state, claimed.private)
			if errs := diagnosticErrors(removed.diags); len(errs) != 0 || !removed.state.IsNull() {
				t.Fatalf("destroy after claim: %s", protoDiagText(removed.diags))
			}
			if deletes := platform.sent(http.MethodDelete, ""); deletes != 1 {
				t.Errorf("destroy after claim sent %d DELETEs, want 1", deletes)
			}
		})
	}
}
