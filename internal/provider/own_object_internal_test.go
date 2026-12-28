package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func clusterUnderID(t *testing.T, uid string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/compute/clusters/c1"):
			body := map[string]any{
				"id": "c1", "clusterType": "/v1/regions/test/compute/cluster-types/test",
				"nodePools": []any{map[string]any{"id": "workers", "nodeCount": 1}},
				"nodeCount": 1, "state": "active", "securityGroups": []any{},
				"displayName": "someone else's",
				"selfLink":    "/v1/regions/test/projects/test/compute/clusters/c1",
				"uid":         uid, "createdAt": "2026-10-23T00:00:00Z", "updatedAt": "2026-10-23T00:00:00Z",
				"health": map[string]string{"state": "healthy"},
			}
			if uid == "" {
				delete(body, "uid")
			}
			writeJSON(w, body)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/networking/vpcs"):
			writeJSON(w, map[string]any{"vpcs": []any{}})
		default:
			writeTestError(t, w, http.StatusNotFound, "not found")
		}
	}))
	t.Cleanup(server.Close)
	return server
}

// A cluster's row belongs to one UID. A refresh that finds another one drops
// the row, and never binds it to the other cluster. The models' mapping has the
// test under this name.
func TestARefreshKeepsTheOriginalClusterUID(t *testing.T) {
	const ours, theirs = identityHeld, identityOther
	for _, tc := range []struct {
		name, held, answered string
	}{
		{"same cluster", ours, ours},
		{"another cluster under the id", ours, theirs},
		{"explicit import takes the first", "", theirs},
		{"a read without a UID keeps the row", ours, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := withMeta(&clusterResource{}, testClusterMeta(t, clusterUnderID(t, tc.answered).URL, time.Minute))
			values := clusterValues("/v1/regions/test/compute/cluster-types/test", "", 1, "active")
			if tc.held == "" {
				delete(values, "uid")
			}
			raw, s := testValue(t, r, values)
			st := tfsdk.State{Raw: raw, Schema: s.Schema}
			req := resource.ReadRequest{State: st}
			freshPrivate(t, &req.Private, nil)
			if tc.held == "" {
				if d := importingKey.set(t.Context(), req.Private, true); d.HasError() {
					t.Fatal(d)
				}
			}
			if d := recordUID(context.Background(), req.Private, tc.held); d.HasError() {
				t.Fatal(d)
			}
			resp := resource.ReadResponse{State: st, Private: req.Private}
			r.Read(context.Background(), req, &resp)
			if resp.Diagnostics.HasError() {
				t.Fatalf("Read: %v", resp.Diagnostics.Errors())
			}
			if tc.held != "" && tc.answered == theirs {
				containsAll(t, "a replaced cluster", diagText(resp.Diagnostics), "another cluster now", ours, theirs)
				if !resp.State.Raw.IsNull() || heldUID(t.Context(), resp.Private) == theirs {
					t.Errorf("the refresh kept a row over another cluster: %v", resp.State.Raw)
				}
				return
			}
			if tc.answered == "" {
				containsAll(t, "a refresh without a UID", diagText(resp.Diagnostics),
					"didn't confirm which cluster answered", "State keeps the previously recorded UID")
				if !resp.State.Raw.Equal(st.Raw) {
					t.Errorf("the refresh changed the row: %v", resp.State.Raw)
				}
				return
			}
			if got, same := heldObject(context.Background(), resp.Private, tc.answered); !same || got != tc.answered {
				t.Errorf("recorded uid = %q, want %q", got, tc.answered)
			}
			if got := stateUID(t, resp.State); got != tc.answered {
				t.Errorf("uid attribute = %q, want the recorded %q", got, tc.answered)
			}
		})
	}
}

// Every kind with a configured id makes the same check, so each is driven
// through its own Read: the same object keeps the row, another drops it.
func TestEveryKindDropsAnObjectRecreatedUnderItsID(t *testing.T) {
	const ours, theirs = "00000000-0000-4000-8000-0000000000aa", "00000000-0000-4000-8000-0000000000bb"
	scoped := map[string]tftypes.Value{"id": str("x1"), "region": str("test"), "project": str("test")}
	with := func(extra map[string]tftypes.Value) map[string]tftypes.Value {
		out := map[string]tftypes.Value{}
		for k, v := range scoped {
			out[k] = v
		}
		for k, v := range extra {
			out[k] = v
		}
		return out
	}
	for _, kind := range []struct {
		name  string
		build func(meta *Meta) resource.Resource
		state map[string]tftypes.Value
		body  map[string]any
	}{
		{"instance group", func(m *Meta) resource.Resource {
			return withMeta(&instanceGroupResource{}, m)
		}, scoped,
			map[string]any{"id": "x1", "state": "active", "clusterType": refreshGroupVersion, "nodePools": []any{}}},
		{"file store", func(m *Meta) resource.Resource { return withMeta(&fileStoreResource{}, m) }, scoped,
			map[string]any{"id": "x1", "state": "available"}},
		{"security group", func(m *Meta) resource.Resource {
			return withMeta(&securityGroupResource{}, m)
		}, scoped,
			map[string]any{"id": "x1", "state": "active"}},
		{"network", func(m *Meta) resource.Resource { return withMeta(&networkResource{}, m) }, scoped,
			map[string]any{"id": "x1", "type": "evpn", "state": "active"}},
		{"subnet", func(m *Meta) resource.Resource { return withMeta(&subnetResource{}, m) }, with(map[string]tftypes.Value{"network": str("n1")}),
			map[string]any{"id": "x1", "state": "active", "cidr": "10.0.0.0/24"}},
		{"VPC peering", func(m *Meta) resource.Resource { return withMeta(&vpcPeeringResource{}, m) }, with(map[string]tftypes.Value{"vpc": str("v1")}),
			map[string]any{"id": "x1", "state": "active"}},
		{"project", func(m *Meta) resource.Resource { return withMeta(&projectResource{}, m) },
			map[string]tftypes.Value{"id": str("x1"), "organization_id": str("org-1")},
			map[string]any{"id": "x1", "organizationId": "org-1", "region": "test"}},
		{"VPC security groups", func(m *Meta) resource.Resource {
			return withMeta(&vpcSecurityGroupsResource{}, m)
		},
			map[string]tftypes.Value{"vpc": str("x1"), "region": str("test"), "project": str("test")},
			map[string]any{"id": "x1", "state": "active", "securityGroups": []any{}}},
	} {
		for _, tc := range []struct {
			name     string
			answered string
			kept     bool
		}{{"same object", ours, true}, {"another object", theirs, false}} {
			t.Run(kind.name+"/"+tc.name, func(t *testing.T) {
				body := map[string]any{"uid": tc.answered}
				for k, v := range kind.body {
					body[k] = v
				}
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/x1") {
						writeJSON(w, body)
						return
					}
					writeJSON(w, map[string]any{})
				}))
				t.Cleanup(server.Close)
				r := kind.build(testClusterMeta(t, server.URL, time.Minute))
				raw, s := testValue(t, r, kind.state)
				req := resource.ReadRequest{State: tfsdk.State{Raw: raw, Schema: s.Schema}}
				freshPrivate(t, &req.Private, nil)
				if d := recordUID(context.Background(), req.Private, ours); d.HasError() {
					t.Fatal(d)
				}
				resp := resource.ReadResponse{State: req.State}
				freshPrivate(t, &resp.Private, nil)
				r.Read(context.Background(), req, &resp)
				if resp.Diagnostics.HasError() {
					t.Fatalf("Read: %v", resp.Diagnostics.Errors())
				}
				if kept := !resp.State.Raw.IsNull(); kept != tc.kept {
					t.Errorf("row kept = %v, want %v (%v)", kept, tc.kept, resp.Diagnostics)
				}
				if _, ok := s.Schema.Attributes["uid"]; ok && tc.kept {
					if got := stateUID(t, resp.State); got != ours || heldUID(context.Background(), resp.Private) != ours {
						t.Errorf("uid attribute = %q and recorded uid = %q, want both %q",
							got, heldUID(context.Background(), resp.Private), ours)
					}
				}
			})
		}
	}
}

// A create keeps the uid of what it made, so a refresh after it can tell that
// object from one made later under the same id.
func TestACreateRecordsTheUIDOfWhatItMade(t *testing.T) {
	t.Run("cluster", func(t *testing.T) {
		g := groupsServer{absent: true}
		r := withMeta(&clusterResource{}, testClusterMeta(t, g.start(t).URL, time.Minute))
		planRaw, s := testValue(t, r, existingCluster(nil))
		resp := resource.CreateResponse{State: tfsdk.State{Raw: tftypes.NewValue(planRaw.Type(), nil), Schema: s.Schema}}
		freshPrivate(t, &resp.Private, nil)
		r.Create(context.Background(), resource.CreateRequest{Plan: tfsdk.Plan{Raw: planRaw, Schema: s.Schema}}, &resp)
		if resp.Diagnostics.HasError() {
			t.Fatalf("create: %v", resp.Diagnostics.Errors())
		}
		if held, _ := heldObject(context.Background(), resp.Private, "x"); held != "00000000-0000-4000-8000-000000000009" {
			t.Errorf("recorded uid = %q", held)
		}
		if got := stateUID(t, resp.State); got != "00000000-0000-4000-8000-000000000009" {
			t.Errorf("uid attribute = %q, want the recorded one", got)
		}
	})
	t.Run("project", func(t *testing.T) {
		api := &regionsAPI{regions: []map[string]any{region("local", true)}}
		r := withMeta(&projectResource{}, regionsMeta(t, api, "local"))
		planRaw, s := testValue(t, r, map[string]tftypes.Value{
			"id": str("cp-production"), "organization_id": str("org-ml"), "region": str("local"),
		})
		resp := resource.CreateResponse{State: tfsdk.State{Raw: planRaw, Schema: s.Schema}}
		freshPrivate(t, &resp.Private, nil)
		r.Create(context.Background(), resource.CreateRequest{Plan: tfsdk.Plan{Raw: planRaw, Schema: s.Schema}}, &resp)
		if resp.Diagnostics.HasError() {
			t.Fatal(resp.Diagnostics)
		}
		if held, _ := heldObject(context.Background(), resp.Private, "x"); held != "00000000-0000-4000-8000-00000000000c" {
			t.Errorf("recorded uid = %q", held)
		}
	})
}

func stateUID(t *testing.T, st tfsdk.State) string {
	t.Helper()
	var uid types.String
	if d := st.GetAttribute(context.Background(), path.Root("uid"), &uid); d.HasError() {
		t.Fatal(d)
	}
	return uid.ValueString()
}

// A create that failed and was kept can later read `active`. The refresh then
// forgets the failure. The delete inside a replacement checks the cluster
// against that record, and stops on one that no longer reads as it did.
func TestARefreshOfAnActiveClusterForgetsItsCreateFailure(t *testing.T) {
	const uid = "00000000-0000-4000-8000-0000000000aa"
	ctx := context.Background()
	r := withMeta(&clusterResource{}, testClusterMeta(t, clusterUnderID(t, uid).URL, time.Minute))
	raw, s := testValue(t, r, clusterValues("/v1/regions/test/compute/cluster-types/test", "", 1, "active"))
	st := tfsdk.State{Raw: raw, Schema: s.Schema}
	req := resource.ReadRequest{State: st}
	freshPrivate(t, &req.Private, nil)
	failed := createRecord{UID: uid, Execution: "create-1", CompletedAt: time.Unix(1, 0).UTC()}
	if d := append(recordUID(ctx, req.Private, uid), failed.save(ctx, req.Private)...); d.HasError() {
		t.Fatal(d)
	}
	resp := resource.ReadResponse{State: st}
	freshPrivate(t, &resp.Private, nil)
	r.Read(ctx, req, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("Read: %v", resp.Diagnostics.Errors())
	}
	if got := loadCreateRecord(ctx, resp.Private, uid); got.failed() {
		t.Errorf("the create record still holds the failure: %+v", got)
	}
}
