package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	sdk "github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/sdk/recovery"
)

func peeringBody(state string) map[string]any {
	return map[string]any{
		"id": "p1", "remoteVpc": "/v1/regions/test/projects/other/networking/vpcs/far",
		"state": state, "selfLink": "/v1/regions/test/projects/elsewhere/networking/vpcs/near/peerings/p1",
	}
}

func peeringPlan(t *testing.T, r resource.Resource, id tftypes.Value) (tfsdk.Plan, resource.SchemaResponse) {
	raw, s := testValue(t, r, map[string]tftypes.Value{
		"id": id, "vpc": str("near"), "region": str("test"), "project": str("elsewhere"),
		"remote_vpc": str("/v1/regions/test/projects/other/networking/vpcs/far"),
	})
	return tfsdk.Plan{Raw: raw, Schema: s.Schema}, s
}

func TestPeeringCreateRequiresImportEvenWhenTheSettingsMatch(t *testing.T) {
	t.Parallel()
	const token = "peering claim token"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodPost {
			writeTestError(t, w, http.StatusConflict, "VPC peering already exists")
			return
		}
		if req.Method != http.MethodGet {
			t.Errorf("claim sent %s, want reads only", req.Method)
			http.Error(w, "unexpected write", http.StatusMethodNotAllowed)
			return
		}
		body := peeringBody("active")
		body["uid"] = heldDeleteUID
		body["tags"] = map[string]string{createTokenTag(): token}
		writeJSON(w, body)
	}))
	t.Cleanup(server.Close)
	r := withMeta(&vpcPeeringResource{}, testClusterMeta(t, server.URL, time.Minute))
	plan, s := peeringPlan(t, r, str("p1"))
	ds := plan.SetAttribute(t.Context(), path.Root(createTokenAttribute), token)
	if ds.HasError() {
		t.Fatal(ds)
	}
	resp := resource.CreateResponse{State: tfsdk.State{Raw: tftypes.NewValue(plan.Raw.Type(), nil), Schema: s.Schema}}
	r.Create(t.Context(), resource.CreateRequest{Plan: plan, Config: tfsdk.Config(plan)}, &resp)
	errs := resp.Diagnostics.Errors()
	if len(errs) != 1 || !resp.State.Raw.IsNull() {
		t.Fatalf("refused peering claim saved state or did not give one error: %v", resp.Diagnostics)
	}
	if !strings.Contains(errs[0].Detail(), "terraform import <address> test/elsewhere/near/p1") {
		t.Fatalf("peering create did not give import advice: %v", errs)
	}
}

func TestPeeringReadAfterA504RecoversOnlyItsGeneratedID(t *testing.T) {
	for _, c := range []struct {
		name, importID string
		id             tftypes.Value
	}{
		{"explicit ID", "test/elsewhere/near/p1", str("p1")},
		{"generated ID", "test/elsewhere/near/" + generatedIDPrefix, tftypes.NewValue(tftypes.String, nil)},
	} {
		t.Run(c.name, func(t *testing.T) {
			resp := createPeeringAfterA504(t, c.id)
			if c.name == "generated ID" {
				assertGeneratedPeeringRecovered(t, resp)
				return
			}
			assertRefusedWithImport(t, resp.Diagnostics, "terraform import <address> "+c.importID)
			if !resp.State.Raw.IsNull() {
				t.Errorf("the refused create saved state: %v", resp.State.Raw)
			}
		})
	}
}

func assertGeneratedPeeringRecovered(t *testing.T, resp resource.CreateResponse) {
	t.Helper()
	if resp.Diagnostics.HasError() || resp.State.Raw.IsNull() {
		t.Fatalf("the peering generated in this apply was not recovered: %v", resp.Diagnostics)
	}
	if id := stateID(t, resp.State); !strings.HasPrefix(id, generatedIDPrefix) {
		t.Errorf("recovered ID = %q, want a generated ID", id)
	}
}

func createPeeringAfterA504(t *testing.T, id tftypes.Value) resource.CreateResponse {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			writeTestError(t, w, http.StatusGatewayTimeout, "workflow not dispatched")
			return
		}
		got := peeringBody("active")
		got["id"] = r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		got["uid"] = heldDeleteUID
		got["selfLink"] = r.URL.Path
		writeJSON(w, got)
	}))
	t.Cleanup(server.Close)
	r := withMeta(&vpcPeeringResource{}, testClusterMeta(t, server.URL, time.Minute))
	plan, schema := peeringPlan(t, r, id)
	resp := resource.CreateResponse{State: tfsdk.State{Raw: tftypes.NewValue(plan.Raw.Type(), nil), Schema: schema.Schema}}
	r.Create(t.Context(), resource.CreateRequest{Plan: plan}, &resp)
	return resp
}

func TestPeeringPlanChecksADerivedIDOnce(t *testing.T) {
	const token = "peering retry"
	id := sdk.DeriveCreateID("elsewhere", "test", vpcPeeringResourceSuffix, token)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/peerings") {
			http.NotFound(w, r)
			return
		}
		requests.Add(1)
		got := peeringBody("active")
		got["id"], got["uid"] = id, heldDeleteUID
		if strings.HasSuffix(r.URL.Path, "/peerings") {
			writeJSON(w, map[string]any{"peerings": []any{got}})
			return
		}
		writeJSON(w, got)
	}))
	t.Cleanup(server.Close)
	r := withMeta(&vpcPeeringResource{}, testClusterMeta(t, server.URL, time.Minute))
	plan, s := peeringPlan(t, r, tftypes.NewValue(tftypes.String, nil))
	if diags := plan.SetAttribute(t.Context(), path.Root(createTokenAttribute), token); diags.HasError() {
		t.Fatal(diags)
	}
	state := tfsdk.State{Raw: tftypes.NewValue(plan.Raw.Type(), nil), Schema: s.Schema}
	resp := resource.ModifyPlanResponse{Plan: plan}
	r.ModifyPlan(t.Context(), resource.ModifyPlanRequest{Plan: plan, Config: tfsdk.Config(plan), State: state}, &resp)
	if requests.Load() != 1 || resp.Diagnostics.HasError() || resp.Diagnostics.WarningsCount() != 1 {
		t.Fatalf("the plan made %d peering reads with diagnostics %v, want one read and one warning", requests.Load(), resp.Diagnostics)
	}
	if !strings.Contains(resp.Diagnostics.Warnings()[0].Detail(), "import") {
		t.Fatalf("the warning omits import advice: %v", resp.Diagnostics)
	}
}

func TestPeeringReadClearsMarker(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body := peeringBody("active")
		body["uid"] = identityHeld
		body["selfLink"] = req.URL.Path
		writeJSON(w, body)
	}))
	defer server.Close()
	r := withMeta(&vpcPeeringResource{}, testClusterMeta(t, server.URL, time.Minute))
	raw, s := testValue(t, r, map[string]tftypes.Value{
		"id": str("p1"), "vpc": str("near"), "region": str("test"), "project": str("test"),
		nameRemoteVPC: str("/v1/regions/test/projects/other/networking/vpcs/far"),
	})
	state := tfsdk.State{Raw: raw, Schema: s.Schema}
	req := resource.ReadRequest{State: state}
	setHeldUID(t, &req.Private, identityHeld)
	marker := replacedPeering{ImportID: "test/test/near/p1", RemoteVPC: "far"}
	if diags := peeringPlannedFromStateKey.set(t.Context(), req.Private, marker); diags.HasError() {
		t.Fatalf("set marker: %v", diags)
	}
	resp := resource.ReadResponse{State: state, Private: req.Private}
	r.Read(t.Context(), req, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("read: %v", resp.Diagnostics)
	}
	if _, ok := peeringPlannedFromStateKey.get(t.Context(), resp.Private); ok {
		t.Error("read persisted the prior peering marker")
	}
}

func TestPeeringDeleteFinal504PollsCommittedDelete(t *testing.T) {
	var c deleteUIDCase
	for _, each := range deleteUIDCases() {
		if each.suffix == vpcPeeringResourceSuffix {
			c = each
		}
	}
	c.timeout = "120s"
	finalReads := 0
	read := func(writes, _ int) deleteView {
		if writes < 7 {
			return deleteView{uid: heldDeleteUID, state: "active"}
		}
		finalReads++
		if finalReads == 1 {
			return deleteView{uid: heldDeleteUID, state: "deleting"}
		}
		return goneView
	}
	answer := func(write int) int {
		if write <= 6 {
			return http.StatusTooManyRequests
		}
		return http.StatusGatewayTimeout
	}
	run := c.destroy(t, read, answer)
	run.checkDestroyed(t, 7)
	if finalReads != 2 {
		t.Errorf("reads after the final 504 = %d, want a deleting observation and a later 404", finalReads)
	}
}

func TestPeeringCreateKeepsScopeWhenTheWaitFails(t *testing.T) {
	server := failingCreate(t, peeringBody("failed"))
	defer server.Close()
	r := withMeta(&vpcPeeringResource{}, testClusterMeta(t, server.URL, time.Minute))
	assertCreateKeepsScope(t, r, map[string]tftypes.Value{
		"id": str("p1"), "vpc": str("near"), "region": str("test"), "project": str("elsewhere"),
		"remote_vpc": str("/v1/regions/test/projects/other/networking/vpcs/far"),
	}, func(req resource.CreateRequest, resp *resource.CreateResponse) {
		r.Create(context.Background(), req, resp)
	})
}
