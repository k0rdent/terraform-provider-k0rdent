package provider

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestClusterUpdateChecksCountsAfterAnotherOperationOvertakesScale(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                string
		workers             int
		readbackUnavailable bool
	}{
		{name: "requested count reached", workers: 2},
		{name: "requested count missing", workers: 3},
		{name: "confirmation read unavailable", workers: 3, readbackUnavailable: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, posts := overtakenScaleResource(t, tc.workers, tc.readbackUnavailable)
			prior, schema := testValue(t, r, existingCluster(map[string]tftypes.Value{
				"node_pool": overtakenScalePools(t, 3), "state": str("active"), "uid": str(identityHeld),
			}))
			plan, _ := testValue(t, r, existingCluster(map[string]tftypes.Value{"node_pool": overtakenScalePools(t, 2)}))
			resp := resource.UpdateResponse{State: tfsdk.State{Raw: prior, Schema: schema.Schema}}
			r.Update(t.Context(), resource.UpdateRequest{
				State: resp.State, Plan: tfsdk.Plan{Raw: plan, Schema: schema.Schema},
			}, &resp)
			if posts.Load() != 1 {
				t.Fatalf("sent %d scale requests, want one: %s", posts.Load(), diagText(resp.Diagnostics))
			}
			var count types.Int64
			if diags := resp.State.GetAttribute(t.Context(), path.Root(nameNodePool).AtMapKey("workers").AtName(nameNodeCount), &count); diags.HasError() {
				t.Fatal(diags)
			}
			if count.ValueInt64() != int64(tc.workers) {
				t.Errorf("state holds %v workers, want %d", count, tc.workers)
			}
			if wantError := tc.workers != 2; resp.Diagnostics.HasError() != wantError {
				t.Fatalf("want scale error %t, got %s", wantError, diagText(resp.Diagnostics))
			}
			if resp.Diagnostics.HasError() && !strings.Contains(diagText(resp.Diagnostics), "3 node(s) in `workers` (requested 2)") {
				t.Errorf("scale error omits observed and requested counts: %s", diagText(resp.Diagnostics))
			}
		})
	}
}

func overtakenScalePools(t *testing.T, workers int64) tftypes.Value {
	t.Helper()
	pools := clusterPoolMap(t, map[string]attr.Value{
		"workers": types.Int64Value(workers), "services": types.Int64Value(4),
	})
	raw, err := pools.ToTerraformValue(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func overtakenScaleResource(t *testing.T, workers int, readbackUnavailable bool) (*clusterResource, *atomic.Int32) {
	t.Helper()
	var posts, reads atomic.Int32
	meta := testClusterMeta(t, "http://localhost", time.Minute)
	meta.Client = testHandlerClient(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch {
		case req.Method == http.MethodPost:
			posts.Add(1)
			writeTestJSON(t, w, http.StatusOK, map[string]any{
				"id": "c1", "uid": identityHeld, "state": "scaling",
				"operation": map[string]string{"executionId": "scale-1", "status": "running"},
			})
		case strings.HasSuffix(req.URL.Path, "/networking/vpcs"):
			writeTestJSON(t, w, http.StatusOK, map[string]any{"items": []any{}, "totalCount": 0})
		case strings.HasSuffix(req.URL.Path, "/runtime/events"):
			writeTestJSON(t, w, http.StatusOK, map[string]any{"events": []any{}})
		case readbackUnavailable && strings.HasSuffix(req.URL.Path, "/clusters/c1") && posts.Load() != 0 && reads.Add(1) == 2:
			writeTestError(t, w, http.StatusForbidden, "fixture refused the confirmation read")
		default:
			count := 3
			reply := map[string]any{"id": "c1", "uid": identityHeld, "state": "active", "clusterType": verRef(1)}
			if posts.Load() > 0 {
				count = workers
				reply["operation"] = map[string]string{"executionId": "scale-2", "status": "succeeded"}
			}
			reply["nodePools"] = []map[string]any{{"id": "workers", "nodeCount": count}, {"id": "services", "nodeCount": 4}}
			writeTestJSON(t, w, http.StatusOK, reply)
		}
	}))
	return withMeta(&clusterResource{}, meta), &posts
}
