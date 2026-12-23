package provider

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func TestResizeOrderAfterRename(t *testing.T) {
	for _, tc := range []struct {
		name        string
		add         bool
		target      int
		beforeScale []string
		want        []string
	}{
		{"drain omitted on confirmation", false, 0, []string{"confirmation", "permit"}, []string{"rename", "workers=2", "services=0"}},
		{"fresh read reverses direction", true, 2, []string{"confirmation", "fresh", "permit"}, []string{"rename", "services=2", "workers=2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := &resizeOrder{add: tc.add, workers: 1, services: 2}
			prior := clusterValues(verRef(1), verRef(1), 1, "active")
			prior[nameNodePool] = resizePools(1, 2)
			if tc.add {
				prior[nameNodePool] = tftypes.NewValue(tftypes.Map{ElementType: clusterPoolTFType()}, map[string]tftypes.Value{
					"workers": clusterPoolTFValue(1), "services": clusterPoolTFValueWithoutCount(t),
				})
			}
			want := clusterValues(verRef(1), verRef(1), 2, "")
			want[nameDisplayName] = str("renamed")
			want[nameNodePool] = resizePools(2, tc.target)
			resp := fixture.update(t, prior, want)
			if resp.Diagnostics.HasError() || !slices.Equal(fixture.beforeScale, tc.beforeScale) || !slices.Equal(fixture.writes, tc.want) {
				t.Fatalf("reads before first scale %v, want %v, writes %v, want %v, diagnostics %v", fixture.beforeScale, tc.beforeScale, fixture.writes, tc.want, resp.Diagnostics)
			}
			var got clusterModel
			if d := resp.State.Get(t.Context(), &got); d.HasError() {
				t.Fatal(d)
			}
			counts, d := clusterPoolsFromModel(t.Context(), got.NodePool)
			expected := map[string]int{"workers": 2, "services": tc.target}
			if d.HasError() || !maps.Equal(counts, expected) || got.DisplayName.ValueString() != "renamed" || fixture.workers != 2 || fixture.services != tc.target {
				t.Fatalf("state name %v, pools %v, live workers=%d services=%d, want renamed with %v, diagnostics %v", got.DisplayName, counts, fixture.workers, fixture.services, expected, d)
			}
		})
	}
}

func TestResizeDirectionChangedBeforeSend(t *testing.T) {
	// Both pools cross their targets after classification, before the first POST.
	fixture := &resizeOrder{workers: 1, services: 3, reverseAtPermit: true}
	prior := clusterValues(verRef(1), verRef(1), 1, "active")
	prior[nameNodePool] = resizePools(1, 3)
	want := clusterValues(verRef(1), verRef(1), 2, "")
	want[nameNodePool] = resizePools(2, 2)
	resp := fixture.update(t, prior, want)
	if !fixture.reversed || len(fixture.writes) != 0 || !strings.Contains(diagText(resp.Diagnostics.Errors()), "changed direction") {
		t.Fatalf("expected a direction change error before any write, reversed=%t, writes %v, diagnostics %v", fixture.reversed, fixture.writes, resp.Diagnostics)
	}
}

func (f *resizeOrder) update(t *testing.T, prior, want map[string]tftypes.Value) resource.UpdateResponse {
	t.Helper()
	r := f.resource(t)
	raw, schema := testValue(t, r, prior)
	planned, _ := testValue(t, r, want)
	state := tfsdk.State{Raw: raw, Schema: schema.Schema}
	resp := resource.UpdateResponse{State: state}
	r.Update(t.Context(), resource.UpdateRequest{State: state, Plan: tfsdk.Plan{Raw: planned, Schema: schema.Schema}}, &resp)
	return resp
}

func resizePools(workers, services int) tftypes.Value {
	return tftypes.NewValue(tftypes.Map{ElementType: clusterPoolTFType()}, map[string]tftypes.Value{
		"workers": clusterPoolTFValue(workers), "services": clusterPoolTFValue(services),
	})
}

type resizeOrder struct {
	add, reverseAtPermit, reversed bool
	workers, services              int
	preflightRead                  bool
	displayName                    string
	beforeScale, writes            []string
}

func (f *resizeOrder) observe(req *http.Request) map[string]any {
	body := map[string]any{"id": "c1", "uid": identityHeld, "clusterType": verRef(1), "state": "active"}
	if f.displayName != "" {
		body["displayName"] = f.displayName
	}
	permit := req.Context().Value(scaleRequestKey{}) != nil
	omitServices := false
	switch {
	case f.add && !f.preflightRead:
		f.preflightRead = true
		omitServices = true
	case permit && f.reverseAtPermit && !f.reversed && len(f.writes) == 0:
		f.workers, f.services = 3, 1
		f.reversed = true
	case len(f.writes) == 1 && f.writes[0] == "rename":
		switch {
		case permit:
			f.beforeScale = append(f.beforeScale, "permit")
		case len(f.beforeScale) == 0:
			f.beforeScale = append(f.beforeScale, "confirmation")
			omitServices = true
		default:
			f.beforeScale = append(f.beforeScale, "fresh")
			if f.add {
				f.workers, f.services = 3, 1
			}
		}
	}
	pools := []any{map[string]any{"id": "workers", "nodeCount": f.workers}}
	if !omitServices {
		pools = append(pools, map[string]any{"id": "services", "nodeCount": f.services})
	}
	body["nodePools"] = pools
	return body
}

func (f *resizeOrder) rename(t *testing.T, w http.ResponseWriter, req *http.Request) {
	t.Helper()
	var patch map[string]string
	if err := json.NewDecoder(req.Body).Decode(&patch); err != nil || len(patch) != 1 || patch["displayName"] != "renamed" {
		t.Fatalf("expected only displayName=renamed, got %v, %v", patch, err)
	}
	f.displayName = patch["displayName"]
	f.writes = append(f.writes, "rename")
	writeJSON(w, map[string]any{"id": "c1", "clusterType": verRef(1), "state": "active", "displayName": f.displayName})
}

func (f *resizeOrder) scale(t *testing.T, w http.ResponseWriter, req *http.Request) {
	t.Helper()
	var body k0rdent.ClusterScaleRequest
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil || len(body.NodePools) != 1 {
		t.Fatalf("expected one pool per request, got %v, %v", body, err)
	}
	pool := body.NodePools[0]
	f.writes = append(f.writes, fmt.Sprintf("%s=%d", pool.Id, pool.NodeCount))
	switch pool.Id {
	case "workers":
		f.workers = pool.NodeCount
	case "services":
		f.services = pool.NodeCount
	default:
		t.Fatalf("unexpected pool %q", pool.Id)
	}
	writeJSON(w, map[string]any{"id": "c1", "clusterType": verRef(1), "state": "active"})
}

func (f *resizeOrder) resource(t *testing.T) *clusterResource {
	t.Helper()
	api := &upgradeAPI{bound: 1, state: "active", workers: 1}
	handler := api.handler(t)
	client, err := k0rdent.NewClientWithResponses("https://test.invalid", k0rdent.WithHTTPClient(doerFunc(func(req *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		switch {
		case req.Method == http.MethodGet && req.URL.Path == identityPath:
			writeJSON(w, f.observe(req))
		case req.Method == http.MethodPatch && req.URL.Path == identityPath:
			f.rename(t, w, req)
		case req.Method == http.MethodPost && req.URL.Path == identityPath+"/scale":
			f.scale(t, w, req)
		case req.Method == http.MethodGet:
			handler.ServeHTTP(w, req)
		default:
			t.Fatalf("unexpected write %s %s", req.Method, req.URL.Path)
		}
		return w.Result(), nil
	})))
	if err != nil {
		t.Fatal(err)
	}
	meta := testClusterMeta(t, "https://test.invalid", time.Second)
	meta.Client = client
	meta.apiVersion = "v1.3.1"
	return withMeta(&clusterResource{}, meta)
}
