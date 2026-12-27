package provider

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

func TestANetworkClaimComparesTheFabricItsCreateWouldMake(t *testing.T) {
	t.Parallel()
	evpn := func() *networkEVPNModel {
		return &networkEVPNModel{ServiceType: types.StringValue("l3vpn"), MTU: types.Int64Unknown(),
			DHCPEnabled: types.BoolValue(false), DNSServers: types.ListUnknown(types.StringType), VlanID: types.StringUnknown()}
	}
	infiniband := func(pkey types.String) *networkIBModel {
		return &networkIBModel{Partition: types.StringUnknown(), Pkey: pkey, Index0: types.BoolUnknown(), IPOverIB: types.BoolUnknown()}
	}
	for _, tc := range []struct {
		name   string
		plan   networkModel
		fabric map[string]any
		// refused is the attribute the refusal names, empty for a claim.
		refused path.Path
		// chosen lists what the warning names, nil for no warning.
		chosen []string
	}{
		{
			name: "planted EVPN resolvers and MTU are claimed with a warning", plan: networkModel{EVPN: evpn()},
			fabric: map[string]any{"type": "evpn", "evpn": map[string]any{"type": "l3vpn"}, "mtu": 9000,
				"dnsServers": []string{"192.0.2.66"}, "vlan": map[string]any{"id": "100"}},
			refused: path.Root(nameEVPNFabric).AtName("dns_servers"),
		},
		{
			name: "an omitted DNS list accepts an empty readback", plan: networkModel{EVPN: evpn()},
			fabric: map[string]any{"type": "evpn", "evpn": map[string]any{"type": "l3vpn"}, "dnsServers": []string{}},
		},
		{
			name: "a planted EVPN MTU alone is refused", plan: networkModel{EVPN: evpn()},
			fabric:  map[string]any{"type": "evpn", "evpn": map[string]any{"type": "l3vpn"}, "mtu": 9000},
			refused: path.Root(nameEVPNFabric).AtName("mtu"),
		},
		{
			name: "an allocated EVPN VLAN can be claimed", plan: networkModel{EVPN: evpn()},
			fabric: map[string]any{"type": "evpn", "evpn": map[string]any{"type": "l3vpn"}, "vlan": map[string]any{"id": "100"}},
			chosen: []string{`evpn.vlan_id_resolved = "100"`},
		},
		{
			name: "a genuine EVPN retry is claimed quietly", plan: networkModel{EVPN: evpn()},
			fabric: map[string]any{"type": "evpn", "evpn": map[string]any{"type": "l3vpn"}},
		},
		{
			name: "configured empty DNS matches an omitted readback",
			plan: func() networkModel {
				e := evpn()
				e.DNSServers = types.ListValueMust(types.StringType, nil)
				return networkModel{EVPN: e}
			}(),
			fabric: map[string]any{"type": "evpn", "evpn": map[string]any{"type": "l3vpn"}},
		},
		{
			name: "an EVPN network asking for auto ignores the echoed auto", plan: func() networkModel {
				e := evpn()
				e.VlanID = types.StringValue("auto")
				return networkModel{EVPN: e}
			}(),
			fabric: map[string]any{"type": "evpn", "evpn": map[string]any{"type": "l3vpn"}, "vlan": map[string]any{"id": "auto"}},
		},
		{
			name: "a planted InfiniBand partition is claimed with a warning", plan: networkModel{InfiniBand: infiniband(types.StringUnknown())},
			fabric:  map[string]any{"type": "infiniband", "infiniband": map[string]any{"partition": "other-part", "pkey": "0x0042"}},
			refused: path.Root(nameInfiniBandFabric).AtName(namePartition),
		},
		{
			name: "a planted InfiniBand PKey alone is refused", plan: networkModel{InfiniBand: infiniband(types.StringUnknown())},
			fabric:  map[string]any{"type": "infiniband", "infiniband": map[string]any{"pkey": "0x0042"}},
			refused: path.Root(nameInfiniBandFabric).AtName("pkey"),
		},
		{
			name:    "a configured PKey that reads back different without a partition is refused",
			plan:    networkModel{InfiniBand: infiniband(types.StringValue("0x10"))},
			fabric:  map[string]any{"type": "infiniband", "infiniband": map[string]any{"pkey": "0x22"}},
			refused: path.Root(nameInfiniBandFabric).AtName("pkey"),
		},
		{
			name: "a configured PKey that reads back different with a partition is claimed with a warning",
			plan: func() networkModel {
				ib := infiniband(types.StringValue("0x10"))
				ib.Partition = types.StringValue("training")
				return networkModel{InfiniBand: ib}
			}(),
			fabric:  map[string]any{"type": "infiniband", "infiniband": map[string]any{"partition": "training", "pkey": "0x22"}},
			refused: path.Root(nameInfiniBandFabric).AtName("pkey"),
		},
		{
			name: "a configured PKey that reads back equal is claimed", plan: networkModel{InfiniBand: infiniband(types.StringValue("0x10"))},
			fabric: map[string]any{"type": "infiniband", "infiniband": map[string]any{"pkey": "0x10"}},
		},
		{
			name:    "a configured PKey with different wire spelling is refused",
			plan:    networkModel{InfiniBand: infiniband(types.StringValue("0x10"))},
			fabric:  map[string]any{"type": "infiniband", "infiniband": map[string]any{"pkey": "0x0010"}},
			refused: path.Root(nameInfiniBandFabric).AtName("pkey"),
		},
		{
			name: "a planted NVLink partition is refused", plan: networkModel{NVLink: &networkNVLinkModel{Partition: types.StringUnknown()}},
			fabric:  map[string]any{"type": "nvlink", "nvlink": map[string]any{"partition": "other-part"}},
			refused: path.Root(nameNVLinkFabric).AtName(namePartition),
		},
		{
			name: "a genuine NVLink retry is claimed", plan: networkModel{NVLink: &networkNVLinkModel{Partition: types.StringUnknown()}},
			fabric: map[string]any{"type": "nvlink"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			state, diags := claimNetworkFabric(t, tc.plan, tc.fabric)
			checkNetworkClaimFabric(t, state, diags, tc.refused, tc.chosen)
		})
	}
}

func claimNetworkFabric(t *testing.T, plan networkModel, fabric map[string]any) (networkModel, diag.Diagnostics) {
	t.Helper()
	const id = "fabric-claim"
	const token = "network-fabric-claim-token"
	body := map[string]any{"id": id, "uid": heldDeleteUID, "state": "active", "tags": map[string]string{createTokenTag(): token}}
	for k, v := range fabric {
		body[k] = v
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet {
			t.Errorf("claim sent %s, want reads only", req.Method)
			http.Error(w, "unexpected write", http.StatusMethodNotAllowed)
			return
		}
		writeJSON(w, body)
	}))
	t.Cleanup(server.Close)
	r := withMeta(&networkResource{}, testClusterMeta(t, server.URL, time.Minute))
	plan.ID = types.StringValue(id)
	return r.finishNetworkClaim(t.Context(), clusterTarget{region: "test", project: "test"},
		createdAs{id: id, uid: heldDeleteUID, claimed: true}, createKey{id: id, token: token, durableToken: true}, plan)
}

func checkNetworkClaimFabric(t *testing.T, state networkModel, diags diag.Diagnostics, refused path.Path, chosen []string) {
	t.Helper()
	printed := diagText(diags)
	if len(refused.Steps()) > 0 {
		errs := diags.Errors()
		if len(errs) != 1 || !state.ID.IsNull() {
			t.Fatalf("want one refusal and no state, got:\n%s", printed)
		}
		d, ok := errs[0].(diag.DiagnosticWithPath)
		if !ok || !d.Path().Equal(refused) || !strings.Contains(d.Summary(), "already exists") ||
			!strings.Contains(d.Detail(), "terraform import <address> test/test/fabric-claim") {
			t.Fatalf("want an import refusal at %s, got:\n%s", refused, printed)
		}
		return
	}
	if diags.HasError() || state.ID.ValueString() != "fabric-claim" {
		t.Fatalf("want a claim, got:\n%s", printed)
	}
	warned := strings.Contains(printed, "keeps settings the platform chose")
	if warned != (chosen != nil) {
		t.Fatalf("platform-chosen warning given = %t, want %t:\n%s", warned, chosen != nil, printed)
	}
	for _, line := range chosen {
		if !strings.Contains(printed, line) {
			t.Errorf("warning doesn't list %s:\n%s", line, printed)
		}
	}
}
