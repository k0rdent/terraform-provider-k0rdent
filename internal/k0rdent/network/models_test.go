package network_test

import (
	"encoding/json"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/network"
)

func TestLayeredNetworkKeepsGeneratedVariants(t *testing.T) {
	const body = `{"id":"fabric","type":"evpn","state":"active","displayName":"","evpn":{"type":"l2vpn"},"dnsServers":[]}`
	var wire k0rdent.Network
	if err := json.Unmarshal([]byte(body), &wire); err != nil {
		t.Fatal(err)
	}
	view, err := network.FromWire(wire)
	if err != nil {
		t.Fatal(err)
	}
	variant, ok := view.AsEVPN()
	if view.ID != "fabric" || view.State != "active" || view.DisplayName == nil || *view.DisplayName != "" ||
		!ok || variant.Evpn.Type != "l2vpn" || variant.DnsServers == nil || len(*variant.DnsServers) != 0 {
		t.Fatalf("unexpected network view: %+v, EVPN %+v", view, variant)
	}
	if generated := view.OriginalJSON(); string(generated) != body {
		t.Fatalf("generated union round trip returned %s", generated)
	}
}

func TestLayeredNetworkKeepsAnUnknownKind(t *testing.T) {
	const body = `{"id":"example","type":"future-fabric","future":{"partition":"shared"}}`
	var wire k0rdent.Network
	if err := json.Unmarshal([]byte(body), &wire); err != nil {
		t.Fatal(err)
	}
	view, err := network.FromWire(wire)
	if err != nil || view.Known() || view.ID != "example" || view.Type != "future-fabric" {
		t.Fatalf("unknown network returned %+v, %v", view, err)
	}
	if generated := view.OriginalJSON(); string(generated) != body {
		t.Fatalf("unknown union round trip returned %s", generated)
	}
}

func TestConstructorsSelectTheGeneratedRequestVariants(t *testing.T) {
	metadata := network.CreateOptions{ID: new("fabric"), Tags: new(map[string]string{})}
	for _, tt := range []struct {
		kind  string
		build func() (k0rdent.NetworkCreateRequest, error)
		want  string
	}{
		{"evpn", func() (k0rdent.NetworkCreateRequest, error) {
			return network.NewEVPNCreate(metadata, network.EVPNOptions{
				ServiceType: "l2vpn", DHCPEnabled: new(false), VLANID: new("auto"), DNSServers: new([]string{}),
			})
		}, `{"dhcpEnabled":false,"dnsServers":[],"evpn":{"type":"l2vpn"},"id":"fabric","tags":{},"type":"evpn","vlan":{"id":"auto"}}`},
		{"infiniband", func() (k0rdent.NetworkCreateRequest, error) {
			return network.NewInfiniBandCreate(metadata, network.InfiniBandOptions{PKey: new("0x1234"), IPOverIB: new(false)})
		}, `{"id":"fabric","infiniband":{"ipOverIb":false,"pkey":"0x1234"},"tags":{},"type":"infiniband"}`},
		{"nvlink", func() (k0rdent.NetworkCreateRequest, error) {
			return network.NewNVLinkCreate(metadata, nil)
		}, `{"id":"fabric","tags":{},"type":"nvlink"}`},
	} {
		t.Run(tt.kind, func(t *testing.T) {
			request, err := tt.build()
			if err != nil {
				t.Fatal(err)
			}
			body, err := json.Marshal(request)
			if err != nil || string(body) != tt.want {
				t.Fatalf("request = %s, %v, want %s", body, err, tt.want)
			}
		})
	}
}
