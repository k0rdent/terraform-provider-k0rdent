package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/createrun"
	sdk "github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/sdk/recovery"
)

// nestedValue builds the value of r's nested attribute name, null except for set.
func nestedValue(t *testing.T, r resource.Resource, name string, set map[string]tftypes.Value) tftypes.Value {
	t.Helper()
	var s resource.SchemaResponse
	r.Schema(context.Background(), resource.SchemaRequest{}, &s)
	object, ok := s.Schema.Attributes[name].GetType().TerraformType(context.Background()).(tftypes.Object)
	if !ok {
		t.Fatalf("%s is not an object", name)
	}
	values := map[string]tftypes.Value{}
	for attr, attrType := range object.AttributeTypes {
		values[attr] = tftypes.NewValue(attrType, nil)
	}
	for attr, v := range set {
		values[attr] = v
	}
	return tftypes.NewValue(object, values)
}

func TestNetworkCreateKeepsScopeWhenTheWaitFails(t *testing.T) {
	server := failingCreate(t, map[string]any{
		"id": "n1", "type": "evpn", "state": "failed", "evpn": map[string]any{"type": "l3vpn"},
	})
	defer server.Close()
	r := withMeta(&networkResource{}, testClusterMeta(t, server.URL, time.Minute))
	assertCreateKeepsScope(t, r, map[string]tftypes.Value{
		"id": str("n1"), "region": str("test"), "project": str("elsewhere"),
		"evpn": nestedValue(t, r, "evpn", map[string]tftypes.Value{"service_type": str("l3vpn")}),
	}, func(req resource.CreateRequest, resp *resource.CreateResponse) {
		r.Create(context.Background(), req, resp)
	})
}

func TestFailedDerivedNetworkCanRecreateAfterDelete(t *testing.T) {
	t.Parallel()
	const token = "reuse-token-after-deleting-failed-network"
	const collection = "/networking/networks"
	id := sdk.DeriveCreateID("elsewhere", "test", networkResourceSuffix, token)
	kind := pendingKinds()["network"]
	config := kind.plan(t, kind.build(&Meta{}))
	delete(config, "id")
	config[createTokenAttribute] = str(token)
	kind.body["id"] = id
	kind.body["uid"] = heldDeleteUID
	platform := &slowPlatform{t: t, id: id, body: kind.body, createState: "failed"}
	platform.answer = func(req *http.Request, body map[string]any) {
		if req.Method == http.MethodGet && body["state"] == "deleting" {
			platform.reap()
		}
	}
	run := newProtocolRun(t, platform.serve().URL, networkResourceSuffix, config, nil)
	null := tftypes.NewValue(run.obj, nil)
	failed := run.apply(t.Context(), null, run.plan(null, nil))
	if errs := diagnosticErrors(failed.diags); len(errs) == 0 || failed.state.IsNull() {
		t.Fatalf("failed create must keep the network in state for teardown, got %v, %v", failed.state, errs)
	}
	removed := run.destroy(failed.state, failed.private)
	if errs := diagnosticErrors(removed.diags); len(errs) != 0 || !removed.state.IsNull() {
		t.Fatalf("destroying the failed network left state %v and diagnostics %v", removed.state, errs)
	}
	if deletes := platform.sent(http.MethodDelete, collection+"/"+id); deletes != 1 {
		t.Fatalf("destroy sent %d DELETEs, want one", deletes)
	}

	platform.mu.Lock()
	platform.createState = "active"
	platform.mu.Unlock()
	recreated := run.apply(t.Context(), null, run.plan(null, nil))
	if errs := diagnosticErrors(recreated.diags); len(errs) != 0 || recreated.state.IsNull() {
		t.Fatalf("reusing the token after teardown gave diagnostics %v and state %v", errs, recreated.state)
	}
	if posts := platform.sent(http.MethodPost, collection); posts != 2 {
		t.Errorf("recreation left %d POSTs to the network collection, want two", posts)
	}
}

func TestRejectedDerivedNetworkCanRecreate(t *testing.T) {
	t.Setenv("TF_DATA_DIR", t.TempDir())
	const token = "reuse-token-after-rejected-network-create"
	id := sdk.DeriveCreateID("elsewhere", "test", networkResourceSuffix, token)
	kind := pendingKinds()["network"]
	config := kind.plan(t, kind.build(&Meta{}))
	delete(config, "id")
	config[createTokenAttribute] = str(token)
	kind.body["id"] = id
	kind.body["uid"] = heldDeleteUID
	platform := &slowPlatform{t: t, id: id, body: kind.body, createState: "active"}
	handler := platform.handler()
	var posts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/networking/networks") && posts.Add(1) == 1 {
			writeTestError(t, w, http.StatusUnprocessableEntity, "fixture: rejected network create")
			return
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	openRun := sync.OnceValues(func() (*createrun.Run, error) {
		store, err := createrun.Open()
		if store != nil {
			t.Cleanup(func() {
				if closeErr := store.Close(); closeErr != nil {
					t.Error(closeErr)
				}
			})
		}
		return store, err
	})
	provider := &aiProvider{
		version: "test", lookupEnv: envMap(saEnv(nil)),
		derivedIDs: derivedCreateIDs{run: openRun},
	}
	run := newProtocolRunWithProvider(t, server.URL, networkResourceSuffix, config, nil, provider)
	null := tftypes.NewValue(run.obj, nil)
	first := run.apply(t.Context(), null, run.plan(null, nil))
	if errs := diagnosticErrors(first.diags); len(errs) == 0 || !first.state.IsNull() || posts.Load() != 1 {
		t.Fatalf("rejected create must leave no state after one POST, got state %v, diagnostics %v and %d POSTs", first.state, errs, posts.Load())
	}
	second := run.apply(t.Context(), null, run.plan(null, nil))
	if errs := diagnosticErrors(second.diags); len(errs) != 0 || second.state.IsNull() || posts.Load() != 2 {
		t.Fatalf("retry must create the network, got state %v, diagnostics %v and %d POSTs", second.state, errs, posts.Load())
	}
}

func TestNetworkClaimWithInvalidUpdateTimeoutHasNoRetryAdvice(t *testing.T) {
	t.Parallel()
	const id = "bad-timeout-claim"
	const token = "network-timeout-claim-token"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet {
			t.Errorf("invalid update timeout allowed a %s request", req.Method)
			http.Error(w, "unexpected write", http.StatusBadRequest)
			return
		}
		writeJSON(w, map[string]any{
			"id": id, "uid": heldDeleteUID, "type": "evpn", "state": "active",
			"evpn": map[string]any{"type": "l3vpn"}, "tags": map[string]string{createTokenTag(): token},
		})
	}))
	t.Cleanup(server.Close)
	r := withMeta(&networkResource{}, testClusterMeta(t, server.URL, time.Minute))
	plan := networkModel{
		ID:          types.StringValue(id),
		DisplayName: types.StringValue("changed during runner loss"),
		EVPN:        &networkEVPNModel{ServiceType: types.StringValue("l3vpn")},
		Timeouts: timeouts.Value{Object: types.ObjectValueMust(
			map[string]attr.Type{"update": types.StringType},
			map[string]attr.Value{"update": types.StringValue("invalid")},
		)},
	}
	_, diags := r.finishNetworkClaim(t.Context(), clusterTarget{region: "test", project: "test"},
		createdAs{id: id, uid: heldDeleteUID, claimed: true}, createKey{id: id, token: token, durableToken: true}, plan)
	printed := diagText(diags)
	if !diags.HasError() || !strings.Contains(printed, "Timeout Cannot Be Parsed") ||
		strings.Contains(printed, "Apply again with the same create token.") {
		t.Fatalf("wanted the timeout error without retry advice, got:\n%s", printed)
	}
}

func TestNetworkClaimChecksTheReturnedID(t *testing.T) {
	t.Parallel()
	const id, token = "original-network", "network-claim-token"
	for _, returned := range []string{id, "another-network"} {
		t.Run(returned, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				writeJSON(w, map[string]any{
					"id": returned, "uid": heldDeleteUID, "type": "evpn", "state": "active",
					"evpn": map[string]any{"type": "l3vpn"}, "tags": map[string]string{createTokenTag(): token},
				})
			}))
			t.Cleanup(server.Close)
			r := withMeta(&networkResource{}, testClusterMeta(t, server.URL, time.Minute))
			made := createdAs{id: id, uid: heldDeleteUID, claimed: true}
			read := r.claimedNetwork(clusterTarget{region: "test", project: "test"}, made, createKey{id: id, token: token, durableToken: true})
			got, _, _, err := read(t.Context())
			if returned == id {
				if err != nil || got == nil {
					t.Fatalf("the matching network could not be read: %v", err)
				}
			} else if err == nil || got != nil {
				t.Errorf("a matching UID and token accepted the wrong ID: %v, %v", got, err)
			}
		})
	}
}

func TestSubnetCreateKeepsScopeWhenTheWaitFails(t *testing.T) {
	server := failingCreate(t, map[string]any{
		"id": "s1", "state": "failed", "prefixLength": 24,
		"addressPool": "/v1/regions/test/networking/address-pools/tenant",
	})
	defer server.Close()
	r := withMeta(&subnetResource{}, testClusterMeta(t, server.URL, time.Minute))
	assertCreateKeepsScope(t, r, map[string]tftypes.Value{
		"id": str("s1"), "network": str("n1"), "region": str("test"), "project": str("elsewhere"),
		"address_pool":  str("/v1/regions/test/networking/address-pools/tenant"),
		"prefix_length": tftypes.NewValue(tftypes.Number, 24),
	}, func(req resource.CreateRequest, resp *resource.CreateResponse) {
		r.Create(context.Background(), req, resp)
	})
}

func TestSecurityGroupCreateKeepsScopeWhenTheWaitFails(t *testing.T) {
	server := failingCreate(t, map[string]any{
		"id": "g1", "state": "failed", "rules": map[string]any{"ingress": []any{}, "egress": []any{}},
	})
	defer server.Close()
	r := withMeta(&securityGroupResource{}, testClusterMeta(t, server.URL, time.Minute))
	assertCreateKeepsScope(t, r, map[string]tftypes.Value{
		"id": str("g1"), "region": str("test"), "project": str("elsewhere"),
	}, func(req resource.CreateRequest, resp *resource.CreateResponse) {
		r.Create(context.Background(), req, resp)
	})
}

func TestNetworkCreateDoesNotClaimAReadbackWithoutAReceipt(t *testing.T) {
	for _, test := range []struct{ name, receipt string }{
		{"malformed", `{"id":`},
		{"no identity", `{"type":"evpn","evpn":{"type":"l3vpn"}}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			checkNetworkCreateRefusesWithoutIdentity(t, test.receipt)
		})
	}
}

func checkNetworkCreateRefusesWithoutIdentity(t *testing.T, receipt string) {
	t.Helper()
	posts, reads := 0, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case http.MethodPost:
			posts++
			w.WriteHeader(http.StatusCreated)
			if _, err := w.Write([]byte(receipt)); err != nil {
				t.Errorf("write: %v", err)
			}
		case http.MethodGet:
			reads++
			if _, err := w.Write([]byte(`{"id":"n1","uid":"00000000-0000-4000-8000-000000000001","type":"evpn","state":"active","evpn":{"type":"l3vpn"}}`)); err != nil {
				t.Errorf("write: %v", err)
			}
		default:
			t.Errorf("unexpected request %s %s", req.Method, req.URL)
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer server.Close()

	r := withMeta(&networkResource{}, testClusterMeta(t, server.URL, time.Minute))
	raw, schema := testValue(t, r, map[string]tftypes.Value{
		"id": str("n1"), "region": str("test"), "project": str("elsewhere"),
		"evpn": nestedValue(t, r, "evpn", map[string]tftypes.Value{"service_type": str("l3vpn")}),
	})
	req := resource.CreateRequest{
		Plan:   tfsdk.Plan{Raw: raw, Schema: schema.Schema},
		Config: tfsdk.Config{Raw: raw, Schema: schema.Schema},
	}
	resp := resource.CreateResponse{State: tfsdk.State{Schema: schema.Schema}}
	r.Create(t.Context(), req, &resp)
	assertRefusedWithImport(t, resp.Diagnostics, "terraform import <address> test/elsewhere/n1")
	if !resp.State.Raw.IsNull() || posts != 1 || reads != 1 {
		t.Fatalf("create left state %v after %d writes and %d reads", resp.State.Raw, posts, reads)
	}
}

func TestScopedCreateKeyRefusesSecondDerivedID(t *testing.T) {
	t.Parallel()
	meta := &Meta{derivedIDs: &derivedCreateIDs{}}
	r := withMeta(&networkResource{}, meta)
	raw, schema := testValue(t, r, map[string]tftypes.Value{createTokenAttribute: str("shared-token")})
	config := tfsdk.Config{Raw: raw, Schema: schema.Schema}
	target := clusterTarget{region: "region", project: "project"}
	var ds diag.Diagnostics
	first, ok := scopedCreateKey(t.Context(), config, types.StringUnknown(), scopedCreateTarget{meta: meta, target: target, resourceType: networkResourceSuffix, tagged: true}, &ds)
	if !ok || !first.derived || ds.HasError() {
		t.Fatalf("first create key = %+v, diagnostics = %v", first, ds)
	}
	second, ok := scopedCreateKey(t.Context(), config, types.StringValue(first.id), scopedCreateTarget{meta: meta, target: target, resourceType: networkResourceSuffix, tagged: true}, &ds)
	if ok || second.id != "" || !ds.HasError() {
		t.Fatalf("duplicate create key = %+v, diagnostics = %v", second, ds)
	}
	diagnostic := diagText(ds)
	for _, want := range []string{
		"Duplicate create token for " + ResourceName(networkResourceSuffix),
		"Another instance in this configuration derives the same ID, " + strconv.Quote(first.id) + ", from the same `create_token`",
		"Make `create_token` unique per instance", "`each.key`", "`count.index`",
	} {
		if !strings.Contains(diagnostic, want) {
			t.Errorf("duplicate create diagnostic does not contain %q:\n%s", want, diagnostic)
		}
	}
}

func TestDebugProviderReconfiguresBeforeReplanningADerivedCreate(t *testing.T) {
	for key, value := range saEnv(nil) {
		t.Setenv(key, value)
	}
	kind := pendingKinds()["network"]
	config := kind.plan(t, kind.build(&Meta{}))
	delete(config, "id")
	config[createTokenAttribute] = str("debug-replan-token")
	platform := &slowPlatform{t: t, body: kind.body}
	endpoint := platform.serve().URL
	run := newProtocolRunWithProvider(t, endpoint, networkResourceSuffix, config, nil, New("debug")())
	null := tftypes.NewValue(run.obj, nil)
	first := run.plan(null, nil)
	if _, errs := run.tryPlan(null, nil); !strings.Contains(strings.Join(errs, "\n"), "Duplicate create token") {
		t.Fatalf("planning two addresses in one configuration gave %v, want a duplicate token refusal", errs)
	}

	schemas, err := run.ps.GetProviderSchema(t.Context(), &tfprotov6.GetProviderSchemaRequest{})
	if err != nil {
		t.Fatal(err)
	}
	providerConfig := nullObjectWith(t, schemas.Provider.ValueType(), map[string]string{
		"endpoint": endpoint, "region": "test", "project": "test", "poll_interval": "5ms",
	})
	configured, err := run.ps.ConfigureProvider(t.Context(), &tfprotov6.ConfigureProviderRequest{Config: providerConfig})
	if err != nil || len(diagnosticErrors(configured.Diagnostics)) != 0 {
		t.Fatalf("reconfigure: %v %v", err, configured)
	}
	second := run.plan(null, nil)
	if !second.state.Equal(first.state) {
		t.Errorf("replan changed the proposed state from %v to %v", first.state, second.state)
	}
}

func TestDerivedCreateConfirmationFailureWarnsAfterSavingState(t *testing.T) {
	t.Parallel()
	meta := &Meta{derivedIDs: &derivedCreateIDs{}}
	var ds diag.Diagnostics
	pending, ok := reserveCreatingDerivedID(meta, networkResourceSuffix, "tf-test", &ds)
	if !ok {
		t.Fatalf("could not reserve the create: %v", ds)
	}
	pending.release(&ds)
	pending.confirm("saved-uid", &ds)
	if ds.HasError() || len(ds.Warnings()) != 1 || ds.Warnings()[0].Summary() != "Could not record the derived create" {
		t.Errorf("confirming the saved object after the reservation was lost returned %v, want a warning", ds)
	}
}
