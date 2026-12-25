package provider

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/network"
)

const claimedToken = "claim-comparison-token"

// claimedPlatform serves one claimed object. A PATCH changes every field but
// the ones in keeps, which a platform that ignores part of the change leaves.
type claimedPlatform struct {
	body    map[string]any
	keeps   []string
	patches []map[string]any
}

func (p *claimedPlatform) client(t *testing.T) *Meta {
	t.Helper()
	client := testHandlerClient(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodPatch {
			var sent map[string]any
			if err := json.NewDecoder(req.Body).Decode(&sent); err != nil {
				t.Error(err)
			}
			p.patches = append(p.patches, maps.Clone(sent))
			for _, field := range p.keeps {
				delete(sent, field)
			}
			maps.Copy(p.body, sent)
		} else if req.Method != http.MethodGet {
			t.Errorf("the claim sent %s", req.Method)
		}
		writeJSON(w, p.body)
	}))
	return &Meta{Client: client, Region: "test", Project: "test", Wait: waitConfig{Timeout: time.Minute, Interval: time.Microsecond}}
}

func TestASecurityGroupClaimReachesThePlannedSettings(t *testing.T) {
	t.Parallel()
	rule := func(port string) ruleModel {
		return ruleModel{Action: types.StringValue("permit"), Protocol: types.StringValue("tcp"),
			SourcePrefix: types.StringValue("0.0.0.0/0"), DestinationPrefix: types.StringValue("0.0.0.0/0"),
			DestinationPortRange: types.StringValue(port)}
	}
	wire := func(port string) map[string]any {
		return map[string]any{"egress": []any{}, "ingress": []any{map[string]any{"action": "permit", "protocol": "tcp",
			"sourcePrefix": "0.0.0.0/0", "destinationPrefix": "0.0.0.0/0", "destinationPortRange": port}}}
	}
	for name, tc := range map[string]struct {
		display string
		team    string
		port    string
		keeps   []string
		patches int
		refused bool
	}{
		"already as planned":               {display: "web", port: "80"},
		"only the rules differ":            {display: "web", port: "443", patches: 1},
		"only the tags differ":             {display: "web", team: "ml", port: "80", patches: 1},
		"the platform keeps the old name":  {display: "new", port: "80", keeps: []string{"displayName"}, patches: 1, refused: true},
		"the platform keeps the old rules": {display: "web", port: "443", keeps: []string{"rules"}, patches: 1, refused: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			platform := &claimedPlatform{keeps: tc.keeps, body: map[string]any{
				"id": "sg1", "uid": identityHeld, "state": "active", "displayName": "web", "rules": wire("80"),
				"tags": map[string]any{createTokenTag(): claimedToken, derivedOwnershipTag: "held"},
			}}
			r := withMeta(&securityGroupResource{}, platform.client(t))
			target := clusterTarget{region: "test", project: "test"}
			key := createKey{id: "sg1", token: claimedToken, durableToken: true}
			plan := securityGroupModel{ID: types.StringValue("sg1"), DisplayName: types.StringValue(tc.display),
				Tags: tagsOf(), TagsAll: tagsOf(), Ingress: []ruleModel{rule(tc.port)}, Egress: []ruleModel{}}
			if tc.team != "" {
				plan.Tags, plan.TagsAll = tagsOf("team", tc.team), tagsOf("team", tc.team)
			}
			ctx := withPermit(t.Context(), func(context.Context) error { return nil })
			_, ds := r.reconcileSecurityGroupClaim(ctx, target, "sg1", claimedToken, plan,
				claimedSecurityGroup(r.meta, target, createdAs{id: "sg1", uid: identityHeld, claimed: true}, key))
			if len(platform.patches) != tc.patches {
				t.Fatalf("sent %d changes, want %d: %s", len(platform.patches), tc.patches, diagText(ds))
			}
			if ds.HasError() != tc.refused || tc.refused && !strings.Contains(diagText(ds), "did not reach the planned settings") {
				t.Fatalf("refused = %t, want %t: %s", ds.HasError(), tc.refused, diagText(ds))
			}
			if tc.team == "" {
				return
			}
			sent, ok := platform.patches[0]["tags"].(map[string]any)
			if !ok || sent["team"] != tc.team || sent[createTokenTag()] != claimedToken || sent[derivedOwnershipTag] != "held" {
				t.Errorf("the change sent tags %v, want the new tag with the create token and receipt kept", platform.patches[0]["tags"])
			}
		})
	}
}

func TestANetworkClaimReachesThePlannedMetadata(t *testing.T) {
	t.Parallel()
	for name, keeps := range map[string][]string{"changed": nil, "the platform keeps the old name": {"displayName"}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			platform := &claimedPlatform{keeps: keeps, body: map[string]any{
				"id": "n1", "uid": identityHeld, "state": "active", "displayName": "old", "type": "nvlink",
				"tags": map[string]any{createTokenTag(): claimedToken},
			}}
			r := withMeta(&networkResource{}, platform.client(t))
			plan := networkModel{ID: types.StringValue("n1"), DisplayName: types.StringValue("new"),
				NVLink: &networkNVLinkModel{Partition: types.StringUnknown()}}
			ctx := withPermit(t.Context(), func(context.Context) error { return nil })
			_, ds := r.finishNetworkClaim(ctx, clusterTarget{region: "test", project: "test"},
				createdAs{id: "n1", uid: identityHeld, claimed: true}, createKey{id: "n1", token: claimedToken, durableToken: true}, plan)
			if len(platform.patches) != 1 {
				t.Fatalf("sent %d changes, want 1: %s", len(platform.patches), diagText(ds))
			}
			if refused := strings.Contains(diagText(ds), "did not reach the planned settings"); refused != (keeps != nil) || ds.HasError() != refused {
				t.Errorf("refused = %t, want %t: %s", refused, keeps != nil, diagText(ds))
			}
		})
	}
}

func TestANetworkClaimRefusesAnotherEVPNSetting(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		mtu     int64
		vlan    string
		claimed bool
	}{
		"as configured": {9000, "100", true},
		"another MTU":   {1500, "100", false},
		"another VLAN":  {9000, "200", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			plan := networkModel{EVPN: &networkEVPNModel{ServiceType: types.StringValue("l3vpn"), MTU: types.Int64Value(tc.mtu),
				DHCPEnabled: types.BoolValue(false), DNSServers: types.ListUnknown(types.StringType), VlanID: types.StringValue(tc.vlan)}}
			state, ds := claimNetworkFabric(t, plan, map[string]any{"type": "evpn", "evpn": map[string]any{"type": "l3vpn"},
				"mtu": 9000, "vlan": map[string]any{"id": "100"}})
			if ds.HasError() == tc.claimed || state.ID.IsNull() == tc.claimed {
				t.Errorf("claimed = %t, want %t: %s", !ds.HasError(), tc.claimed, diagText(ds))
			}
			if !tc.claimed && !strings.Contains(diagText(ds), "Cannot confirm a create-only setting") {
				t.Errorf("the refusal doesn't name the setting: %s", diagText(ds))
			}
		})
	}
}

// A cluster makes networks of its own, and its tags can hold a copied token.
func TestAClustersOwnNetworkIsNeverClaimed(t *testing.T) {
	t.Parallel()
	tags, owner := map[string]string{createTokenTag(): claimedToken}, "c1"
	key := createKey{id: "n1", token: claimedToken, durableToken: true}
	if proof := (networkView{Network: network.Network{ID: "n1", Tags: &tags}}).createProof(key, "n1"); proof != claimedToken {
		t.Errorf("proof for a network of its own = %q, want its token", proof)
	}
	if proof := (networkView{Network: network.Network{ID: "n1", Tags: &tags, ClusterID: &owner}}).createProof(key, "n1"); proof != "" {
		t.Errorf("proof for a cluster's network = %q, want none", proof)
	}
}

func TestAClusterClaimComparesEverySSHUser(t *testing.T) {
	t.Parallel()
	const key, other = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB"
	user := func(name, sudo, display string, keys ...string) k0rdent.SshUser {
		return k0rdent.SshUser{Username: name, Sudo: &sudo, DisplayName: &display, SshPublicKeys: &keys}
	}
	want := []k0rdent.SshUser{user("ops", "ALL", "Ops", key)}
	for name, tc := range map[string]struct {
		got   []k0rdent.SshUser
		match bool
	}{
		"the same user":       {[]k0rdent.SshUser{user("ops", "ALL", "Ops", key)}, true},
		"one user more":       {[]k0rdent.SshUser{user("ops", "ALL", "Ops", key), user("planted", "ALL", "", other)}, false},
		"no user":             {nil, false},
		"another username":    {[]k0rdent.SshUser{user("root", "ALL", "Ops", key)}, false},
		"another sudo right":  {[]k0rdent.SshUser{user("ops", "", "Ops", key)}, false},
		"another description": {[]k0rdent.SshUser{user("ops", "ALL", "Other", key)}, false},
		"another key":         {[]k0rdent.SshUser{user("ops", "ALL", "Ops", other)}, false},
		"one key more":        {[]k0rdent.SshUser{user("ops", "ALL", "Ops", key, other)}, false},
	} {
		if got := (&clusterResource{}).claimSSHMatches(t.Context(), tc.got, want); got != tc.match {
			t.Errorf("%s: match = %t, want %t", name, got, tc.match)
		}
	}
}

func TestAClusterClaimRefusesAnotherClusterType(t *testing.T) {
	t.Parallel()
	for name, bound := range map[string]string{
		"another ClusterType": "/v1/regions/test/compute/cluster-types/other/versions/1",
		"none reported":       "",
	} {
		platform := &claimedPlatform{body: map[string]any{}}
		r := withMeta(&clusterResource{}, platform.client(t))
		body := map[string]any{"id": "c1", "uid": identityHeld, "state": "active"}
		if bound != "" {
			body["clusterType"] = bound
		}
		var ds diag.Diagnostics
		claim := clusterClaim{r: r, h: heldTestCluster(r, identityHeld), observed: &clusterCreateObservation{},
			plan: clusterModel{ClusterType: types.StringValue("/v1/regions/test/compute/cluster-types/mine")}}
		if claim.confirmInputs(t.Context(), *decodeAs[cluster.Observation](t, body), &ds) || !strings.Contains(diagText(ds), "different ClusterType") {
			t.Errorf("%s: want a refusal that names the ClusterType, got %s", name, diagText(ds))
		}
	}
}
