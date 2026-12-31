package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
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

// Matching settings alone aren't proof. A peering is taken over on its exact
// token, and one with another token is refused.
func TestPeeringCreateTakesOverOnlyItsOwnToken(t *testing.T) {
	t.Parallel()
	const token = "peering claim token"
	for name, carried := range map[string]string{"its token": token, "another token": "another create"} {
		t.Run(name, func(t *testing.T) { checkPeeringClaim(t, token, carried) })
	}
}

func checkPeeringClaim(t *testing.T, token, carried string) {
	t.Parallel()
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
		body["tags"] = map[string]string{createTokenTag(): carried}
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
	freshPrivate(t, &resp.Private, nil)
	r.Create(t.Context(), resource.CreateRequest{Plan: plan, Config: tfsdk.Config(plan)}, &resp)
	if carried == token {
		if resp.Diagnostics.HasError() || stateID(t, resp.State) != "p1" || heldUID(t.Context(), resp.Private) != heldDeleteUID {
			t.Fatalf("the peering with this token wasn't taken over: %v", resp.Diagnostics)
		}
		return
	}
	errs := resp.Diagnostics.Errors()
	if len(errs) != 1 || !resp.State.Raw.IsNull() {
		t.Fatalf("refused peering claim saved state or did not give one error: %v", resp.Diagnostics)
	}
	if detail := errs[0].Detail(); !strings.Contains(detail, "Set `create_token` back") || strings.Contains(detail, adoptLine(heldDeleteUID)) {
		t.Fatalf("peering create did not say that only the original token helps: %v", errs)
	}
}

func TestPeeringReadAfterA504RecoversOnlyItsOwnToken(t *testing.T) {
	t.Run("this create's token", func(t *testing.T) {
		resp := createPeeringAfterA504(t, true)
		if resp.Diagnostics.HasError() || resp.State.Raw.IsNull() || stateID(t, resp.State) != "p1" {
			t.Fatalf("the peering this apply made was not recovered: %v", resp.Diagnostics)
		}
	})
	t.Run("no token", func(t *testing.T) {
		resp := createPeeringAfterA504(t, false)
		assertRefusedWithAdopt(t, resp.Diagnostics, heldDeleteUID)
		if !resp.State.Raw.IsNull() {
			t.Errorf("the refused create saved state: %v", resp.State.Raw)
		}
	})
}

// createPeeringAfterA504 creates a peering whose create answers 504. The read
// finds one under its ID, with the tags the create sent only when own is true.
func createPeeringAfterA504(t *testing.T, own bool) resource.CreateResponse {
	t.Helper()
	var sent atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && sent.Load() == nil {
			writeTestError(t, w, http.StatusNotFound, "peering not found")
			return
		}
		if r.Method == http.MethodPost {
			var body struct {
				Tags map[string]string `json:"tags"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("create body: %v", err)
			}
			sent.Store(body.Tags)
			writeTestError(t, w, http.StatusGatewayTimeout, "workflow not dispatched")
			return
		}
		got := peeringBody("active")
		got["id"] = r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		got["uid"] = heldDeleteUID
		got["selfLink"] = r.URL.Path
		if own {
			got["tags"] = sent.Load()
		}
		writeJSON(w, got)
	}))
	t.Cleanup(server.Close)
	r := withMeta(&vpcPeeringResource{}, testClusterMeta(t, server.URL, time.Minute))
	plan, schema := peeringPlan(t, r, str("p1"))
	resp := resource.CreateResponse{State: tfsdk.State{Raw: tftypes.NewValue(plan.Raw.Type(), nil), Schema: schema.Schema}}
	r.Create(t.Context(), resource.CreateRequest{Plan: plan}, &resp)
	return resp
}

// TestPeeringPlanChecksADerivedIDOnce checks that planning lists peerings once
// and reports how apply will handle the peering with the derived ID.
func TestPeeringPlanChecksADerivedIDOnce(t *testing.T) {
	const token = "peering retry"
	for name, tc := range map[string]struct{ carried, says, silence string }{
		"its token": {token, "This apply takes over", "    adopt_uid = "},
		"no token":  {"", "    adopt_uid = ", "This apply takes over"},
	} {
		t.Run(name, func(t *testing.T) { checkDerivedPeeringPlan(t, token, tc.carried, tc.says, tc.silence) })
	}
}

func checkDerivedPeeringPlan(t *testing.T, token, carried, says, silence string) {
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
		if carried != "" {
			got["tags"] = map[string]string{createTokenTag(): carried}
		}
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
	if requests.Load() != 1 || resp.Diagnostics.HasError() {
		t.Fatalf("the plan made %d peering reads with diagnostics %v, want one read and no error", requests.Load(), resp.Diagnostics)
	}
	if text := diagText(resp.Diagnostics); strings.Count(text, says) != 1 || strings.Contains(text, silence) {
		t.Fatalf("want %q once and no %q: %v", says, silence, resp.Diagnostics)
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
	t.Parallel()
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
	// Run the retry backoffs on the test clock, with the same delete limit.
	synctest.Test(t, func(t *testing.T) {
		run := c.destroyInBubble(t, read, answer)
		run.checkDestroyed(t, 7)
		if finalReads != 2 {
			t.Errorf("reads after the final 504 = %d, want a deleting observation and a later 404", finalReads)
		}
	})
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
