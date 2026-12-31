package provider

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

func TestStoreScaleCountsKeepsResponseWhenTotalWriteFails(t *testing.T) {
	raw, schema := testValue(t, &clusterResource{}, clusterValues(verRef(1), verRef(1), 2, "active"))
	// The pool count can be written, but the subsequent total write must fail.
	delete(schema.Schema.Attributes, nameNodeCount)
	resp := resource.UpdateResponse{State: tfsdk.State{Raw: raw, Schema: schema.Schema}}
	u := clusterUpdate{resp: &resp}
	counts := cluster.SettledSizes{ByID: map[string]int64{"workers": 3}, Total: 3}
	if u.storeScaleCounts(t.Context(), counts) {
		t.Fatal("stored scale counts with no total node count attribute in the schema")
	}
	if !resp.State.Raw.Equal(raw) {
		t.Error("the response state changed despite the failed total write")
	}
}

func TestOrdinaryScaleRefusalRecordsOnlyConfirmedProgress(t *testing.T) {
	for _, tc := range []struct {
		name, readback string
		refuse         int32
		workers        int64
	}{
		{"second refused", "same", 2, 3},
		{"read failed", "unavailable", 2, 2},
		{"another UID", "another", 2, 2},
		{"first refused", "", 1, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := &partialScaleAPI{t: t, refuse: tc.refuse, readback: tc.readback}
			resp := ordinaryPartialScale(t, api)
			if !resp.Diagnostics.HasError() || !strings.Contains(diagText(resp.Diagnostics), "fixture refused the scale") {
				t.Fatalf("the scale refusal was lost: %v", resp.Diagnostics)
			}
			const advice = "The counts in state may be stale. The next plan reads them again."
			if got := strings.Contains(diagText(resp.Diagnostics.Warnings()), advice); got != (tc.readback == "unavailable") {
				t.Errorf("stale count warning present = %t: %v", got, resp.Diagnostics.Warnings())
			}
			for id, want := range map[string]int64{"workers": tc.workers, "cpu": 2} {
				var count types.Int64
				at := path.Root(nameNodePool).AtMapKey(id).AtName(nameNodeCount)
				if d := resp.State.GetAttribute(t.Context(), at, &count); d.HasError() || count.ValueInt64() != want {
					t.Errorf("%s in state = %v, want %d: %v", at, count, want, d)
				}
			}
			var total types.Int64
			if d := resp.State.GetAttribute(t.Context(), path.Root(nameNodeCount), &total); d.HasError() || total.ValueInt64() != tc.workers+2 {
				t.Errorf("total in state = %v, want %d: %v", total, tc.workers+2, d)
			}
			if got := stateAttr(t, resp.State, "uid"); got != identityHeld {
				t.Errorf("UID in state = %q, want %q", got, identityHeld)
			}
			wantReads := int32(1)
			if tc.refuse == 1 {
				wantReads = 0
			} else if tc.readback == "unavailable" {
				wantReads = partialScaleReads
			}
			if got := api.afterRefusal.Load(); got != wantReads || api.posts.Load() != tc.refuse {
				t.Errorf("got %d writes and %d reads after refusal, want %d writes and %d reads", api.posts.Load(), got, tc.refuse, wantReads)
			}
		})
	}
}

type partialScaleAPI struct {
	t                   *testing.T
	refuse              int32
	readback            string
	posts, afterRefusal atomic.Int32
}

func (a *partialScaleAPI) serve(w http.ResponseWriter, req *http.Request) {
	workers, uid := 2, identityHeld
	if req.Method == http.MethodPost {
		if a.posts.Add(1) == a.refuse {
			writeTestError(a.t, w, http.StatusForbidden, "fixture refused the scale")
			return
		}
	}
	if a.posts.Load() > 0 {
		workers = 3
	}
	if req.Method == http.MethodGet && a.posts.Load() == a.refuse {
		a.afterRefusal.Add(1)
		switch a.readback {
		case "unavailable":
			w.WriteHeader(http.StatusForbidden)
			return
		case "another":
			uid = identityOther
		}
	}
	writeTestJSON(a.t, w, http.StatusOK, map[string]any{
		"id": "c1", "uid": uid, "state": "active", "clusterType": verRef(1),
		"nodePools": []map[string]any{{"id": "workers", "nodeCount": workers}, {"id": "cpu", "nodeCount": 2}},
	})
}

func ordinaryPartialScale(t *testing.T, api *partialScaleAPI) resource.UpdateResponse {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(api.serve))
	t.Cleanup(server.Close)
	r := withMeta(&clusterResource{}, testClusterMeta(t, server.URL, time.Minute))
	values := func(workers, cpu int) map[string]tftypes.Value {
		v := clusterValues(verRef(1), verRef(1), workers, "active")
		v[nameNodePool] = withValues(t, workersValue(workers), map[string]tftypes.Value{"cpu": clusterPoolTFValue(cpu)})
		v[nameNodeCount] = num(int64(workers + cpu))
		return v
	}
	raw, schema := testValue(t, r, values(2, 2))
	planRaw, _ := testValue(t, r, values(3, 1))
	resp := resource.UpdateResponse{State: tfsdk.State{Raw: raw, Schema: schema.Schema}}
	planned := tfsdk.Plan{Raw: planRaw, Schema: schema.Schema}
	u := clusterUpdate{r: r, resp: &resp, h: heldTestCluster(r, identityHeld)}
	if d := resp.State.Get(t.Context(), &u.state); d.HasError() {
		t.Fatal(d)
	}
	if d := planned.Get(t.Context(), &u.plan); d.HasError() {
		t.Fatal(d)
	}
	if u.upgradeOrScale(clusterWriteContext(t.Context(), u.h)) {
		t.Fatal("the update succeeded despite the scale refusal")
	}
	return resp
}
