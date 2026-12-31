package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

const hostsVPCURI = "/v1/regions/r1/projects/p1/networking/vpcs/hosts"

func TestRemoteVPCURI(t *testing.T) {
	target := clusterTarget{region: "r1", project: "p1"}
	for in, want := range map[string]string{
		"hosts":     hostsVPCURI,
		hostsVPCURI: hostsVPCURI,
		"/v1/regions/r1/projects/other/networking/vpcs/far": "/v1/regions/r1/projects/other/networking/vpcs/far",
	} {
		if got := remoteVPCURI(target, in); got != want {
			t.Errorf("remoteVPCURI(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSameRemoteVPC(t *testing.T) {
	target := clusterTarget{region: "r1", project: "p1"}
	tests := []struct {
		a, b string
		want bool
	}{
		{"hosts", "hosts", true},
		{"hosts", hostsVPCURI, true},
		{hostsVPCURI, "https://api.example.com" + hostsVPCURI, true},
		{"hosts", "cluster", false},
		{"hosts", "/v1/regions/r1/projects/other/networking/vpcs/hosts", false},
		{"hosts", "/v1/regions/r2/projects/p1/networking/vpcs/hosts", false},
		{"hosts", "not a vpc/at all", false},
	}
	for _, tt := range tests {
		if got := sameRemoteVPC(target, tt.a, tt.b); got != tt.want {
			t.Errorf("sameRemoteVPC(%q, %q) = %v, want %v", tt.a, tt.b, got, tt.want)
		}
	}
}

// Moving between an id and the self_link of the same VPC replaces nothing.
// Another VPC, or one not known at plan, replaces.
func TestRemoteVPCReplacesOnlyForAnotherVPC(t *testing.T) {
	r := &vpcPeeringResource{}
	tests := []struct {
		name        string
		prior, plan types.String
		want        bool
	}{
		{"id to its self_link", types.StringValue("hosts"), types.StringValue(hostsVPCURI), false},
		{"self_link to its id", types.StringValue(hostsVPCURI), types.StringValue("hosts"), false},
		{"another id", types.StringValue("hosts"), types.StringValue("cluster"), true},
		{"the same id in another project", types.StringValue("hosts"), types.StringValue("/v1/regions/r1/projects/other/networking/vpcs/hosts"), true},
		{"not known at plan", types.StringValue("hosts"), types.StringUnknown(), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw, s := testValue(t, r, map[string]tftypes.Value{
				"id": str("x"), "region": str("r1"), "project": str("p1"), "vpc": str("cluster"),
				"remote_vpc": str(tt.prior.ValueString()),
			})
			var resp stringplanmodifier.RequiresReplaceIfFuncResponse
			remoteVPCRequiresReplace(context.Background(), planmodifier.StringRequest{
				State: tfsdk.State{Raw: raw, Schema: s.Schema}, StateValue: tt.prior, PlanValue: tt.plan,
			}, &resp)
			if resp.Diagnostics.HasError() {
				t.Fatal(resp.Diagnostics)
			}
			if resp.RequiresReplace != tt.want {
				t.Errorf("RequiresReplace = %v, want %v", resp.RequiresReplace, tt.want)
			}
		})
	}
}

func TestRemoteVPCChecksAnIdAsOne(t *testing.T) {
	for value, ok := range map[string]bool{
		"hosts":       true,
		hostsVPCURI:   true,
		"Hosts":       false,
		"hosts?x=1":   false,
		"hosts-":      false,
		"vpc-0h2wq6d": true,
	} {
		var resp validator.StringResponse
		remoteVPCReference.ValidateString(context.Background(), validator.StringRequest{
			Path: path.Root("remote_vpc"), ConfigValue: types.StringValue(value),
		}, &resp)
		if resp.Diagnostics.HasError() == ok {
			t.Errorf("%q: errors %v, want accepted %v", value, resp.Diagnostics, ok)
		}
	}
}

// A create with an id sends the URI the API takes, and state keeps the id,
// so the next plan is empty.
func TestPeeringCreateSendsAnIdAsItsURI(t *testing.T) {
	t.Parallel()
	checkPeeringCreateRemote(t, "hosts", hostsVPCURI)
}

func TestPeeringCreateSendsAnAbsoluteURLAsItsPath(t *testing.T) {
	t.Parallel()
	const remote = "/v1/regions/r1/projects/other/networking/vpcs/far"
	checkPeeringCreateRemote(t, "https://api.example.test/prefix"+remote, remote)
}

func checkPeeringCreateRemote(t *testing.T, configured, wantPath string) {
	t.Helper()
	var mu sync.Mutex
	sent := ""
	client := testHandlerClient(t, absentUntilCreated(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		defer mu.Unlock()
		peering := map[string]any{
			"id": "p1", "state": "active", "remoteVpc": sent,
			"selfLink": "/v1/regions/r1/projects/p1/networking/vpcs/cluster/peerings/p1",
			"uid":      "00000000-0000-4000-8000-0000000000e2",
		}
		switch {
		case r.Method == http.MethodPost:
			var body struct {
				RemoteVpc string            `json:"remoteVpc"`
				Tags      map[string]string `json:"tags"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("read create: %v", err)
			}
			sent = body.RemoteVpc
			peering["remoteVpc"], peering["tags"] = sent, body.Tags
			w.WriteHeader(http.StatusCreated)
		case strings.HasSuffix(r.URL.Path, "/peerings"):
			if err := json.NewEncoder(w).Encode(map[string]any{"peerings": []any{}}); err != nil {
				t.Errorf("write: %v", err)
			}
			return
		}
		if err := json.NewEncoder(w).Encode(peering); err != nil {
			t.Errorf("write: %v", err)
		}
	})))

	r := withMeta(&vpcPeeringResource{}, &Meta{Client: client, Region: "r1", Project: "p1", Wait: waitConfig{Timeout: time.Minute}})
	raw, s := testValue(t, r, map[string]tftypes.Value{
		"id": str("p1"), "vpc": str("cluster"), "region": str("r1"), "project": str("p1"),
		"remote_vpc": str(configured),
	})
	resp := resource.CreateResponse{State: tfsdk.State{Raw: tftypes.NewValue(raw.Type(), nil), Schema: s.Schema}}
	r.Create(context.Background(), resource.CreateRequest{Plan: tfsdk.Plan{Raw: raw, Schema: s.Schema}}, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics.Errors())
	}
	if sent != wantPath {
		t.Errorf("the create sent remoteVpc %q, want %q", sent, wantPath)
	}
	var remote types.String
	resp.State.GetAttribute(context.Background(), path.Root("remote_vpc"), &remote)
	if remote.ValueString() != configured {
		t.Errorf("remote_vpc in state = %s, want %q", remote, configured)
	}
}

func TestPeeringCreateRefusesADifferentRemoteVPC(t *testing.T) {
	for _, tc := range []struct {
		name, receiptRemote, wantStateRemote string
	}{
		{name: "wrong remote", receiptRemote: "vpc-c"},
		{name: "no remote", wantStateRemote: "vpc-c"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := createPeeringWithRemoteDisagreement(t, tc.receiptRemote)
			if !resp.Diagnostics.HasError() || !strings.Contains(diagText(resp.Diagnostics), "another remote VPC") {
				t.Errorf("apply should reject the remote identity mismatch: %s", diagText(resp.Diagnostics))
			}
			checkPeeringMismatchState(t, resp.State, tc.wantStateRemote)
		})
	}
}

func checkPeeringMismatchState(t *testing.T, state tfsdk.State, wantRemote string) {
	t.Helper()
	if wantRemote == "" {
		if !state.Raw.IsNull() {
			t.Errorf("state recorded a peering from the wrong create receipt: %v", state.Raw)
		}
		return
	}
	var remote types.String
	ds := state.GetAttribute(t.Context(), path.Root("remote_vpc"), &remote)
	if ds.HasError() || remote.ValueString() != wantRemote {
		t.Errorf("remote_vpc in state = %v, want observed %q: %v", remote, wantRemote, ds)
	}
}

func createPeeringWithRemoteDisagreement(t *testing.T, receiptRemote string) resource.CreateResponse {
	t.Helper()
	server := httptest.NewServer(absentUntilCreated(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		peering := map[string]any{
			"id": "peer", "state": "active", "remoteVpc": "vpc-c",
			"uid":      "00000000-0000-4000-8000-0000000000e2",
			"selfLink": "/v1/regions/r1/projects/p1/networking/vpcs/vpc-a/peerings/peer",
		}
		switch {
		case req.Method == http.MethodPost:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			if receiptRemote == "" {
				delete(peering, "remoteVpc")
			} else {
				peering["remoteVpc"] = receiptRemote
			}
		case strings.HasSuffix(req.URL.Path, "/peerings"):
			writeJSON(w, map[string]any{"peerings": []any{}})
			return
		}
		writeJSON(w, peering)
	})))
	t.Cleanup(server.Close)
	r := withMeta(&vpcPeeringResource{}, testClusterMeta(t, server.URL, time.Minute))
	raw, s := testValue(t, r, map[string]tftypes.Value{
		"id": str("peer"), "vpc": str("vpc-a"), "region": str("r1"), "project": str("p1"),
		"remote_vpc": str("vpc-b"),
	})
	resp := resource.CreateResponse{State: tfsdk.State{Raw: tftypes.NewValue(raw.Type(), nil), Schema: s.Schema}}
	r.Create(t.Context(), resource.CreateRequest{Plan: tfsdk.Plan{Raw: raw, Schema: s.Schema}}, &resp)
	return resp
}
