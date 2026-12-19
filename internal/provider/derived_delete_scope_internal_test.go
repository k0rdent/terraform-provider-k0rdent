package provider

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"

	sdk "github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/sdk/recovery"
)

func TestDerivedIDCanBeReusedAfterDelete(t *testing.T) {
	t.Parallel()
	const scoped = "/v1/regions/test/projects/elsewhere"
	t.Run("file store", func(t *testing.T) {
		checkDerivedIDReuse(t, derivedIDScope{clusterTarget{region: "test", project: "elsewhere"}, fileStoreResourceSuffix},
			scoped+"/storage/file-stores", fileStorePlan(nil), fileStoreBody("active"))
	})
	t.Run("project", func(t *testing.T) {
		body := projectBody("active", "", "")
		body["region"] = "test"
		checkDerivedIDReuse(t, derivedIDScope{clusterTarget{region: "test", project: "org-ml"}, projectResourceSuffix},
			"/v1/regions/global/organizations/org-ml/projects", map[string]tftypes.Value{
				"region": str("test"), "organization_id": str("org-ml"),
			}, body)
	})
	t.Run("network", func(t *testing.T) {
		kind := pendingKinds()["network"]
		checkDerivedIDReuse(t, derivedIDScope{clusterTarget{region: "test", project: "elsewhere"}, networkResourceSuffix},
			scoped+"/networking/networks", kind.plan(t, kind.build(&Meta{})), kind.body)
	})
}

func checkDerivedIDReuse(t *testing.T, scope derivedIDScope, collection string, config map[string]tftypes.Value, body map[string]any) {
	t.Helper()
	const token = "reuse-previously-held-id-after-delete"
	id := sdk.DeriveCreateID(scope.target.project, scope.target.region, scope.resourceType, token)
	delete(config, "id")
	config[createTokenAttribute] = str(token)
	body["id"], body["selfLink"] = id, collection+"/"+id
	platform := &slowPlatform{t: t, id: id, body: body, createState: "active"}
	platform.answer = func(req *http.Request, _ map[string]any) {
		if req.Method == http.MethodDelete {
			platform.reap()
		}
	}
	server := httptest.NewServer(withProjectHostingRegion(platform.handler()))
	t.Cleanup(server.Close)
	run := newProtocolRun(t, server.URL, scope.resourceType, config, nil)
	null := tftypes.NewValue(run.obj, nil)
	created := run.apply(t.Context(), null, run.plan(null, nil))
	if errs := diagnosticErrors(created.diags); len(errs) != 0 || created.state.IsNull() {
		t.Fatalf("create gave diagnostics %v and state %v", errs, created.state)
	}

	// Planning from the existing state records the ID as held in this provider.
	run.plan(created.state, created.private)
	if _, errs := run.tryPlan(null, nil); !strings.Contains(strings.Join(errs, "\n"), "already held in state") {
		t.Fatalf("planning another create before deletion gave %v, want a held ID error", errs)
	}
	removed := run.destroy(created.state, created.private)
	if errs := diagnosticErrors(removed.diags); len(errs) != 0 || !removed.state.IsNull() {
		t.Fatalf("destroy gave diagnostics %v and state %v", errs, removed.state)
	}
	if deletes := platform.sent(http.MethodDelete, collection+"/"+id); deletes != 1 {
		t.Fatalf("destroy sent %d DELETEs, want one", deletes)
	}

	recreated := run.apply(t.Context(), null, run.plan(null, nil))
	if errs := diagnosticErrors(recreated.diags); len(errs) != 0 || recreated.state.IsNull() {
		t.Fatalf("recreate gave diagnostics %v and state %v", errs, recreated.state)
	}
	if posts := platform.sent(http.MethodPost, collection); posts != 2 {
		t.Errorf("create and recreate sent %d POSTs, want two", posts)
	}
}
