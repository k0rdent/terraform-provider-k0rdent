package main

import (
	"net/http"
	"strings"
	"testing"
)

// API v1.3.0 stores a network's fabric as the create sent it and reports it
// back unchanged: `vlan.id = "auto"` stays "auto", a PKey sent comes back,
// and none sent means none reported.
func TestANetworkReportsItsFabricAsSent(t *testing.T) {
	s := newState()
	for _, tc := range []struct{ name, body, block, key, want string }{
		{"auto", `{"id":"auto","type":"evpn","evpn":{"type":"l3vpn"},"vlan":{"id":"auto"}}`, "vlan", "id", "auto"},
		{"resolved", `{"id":"resolved","displayName":"` + vlanResolves + `","type":"evpn","evpn":{"type":"l3vpn"},"vlan":{"id":"auto"}}`, "vlan", "id", "4001"},
		{"named", `{"id":"named","type":"evpn","evpn":{"type":"l3vpn"},"vlan":{"id":"100"}}`, "vlan", "id", "100"},
		{"pkey", `{"id":"pkey","type":"infiniband","infiniband":{"partition":"p","pkey":"0x10"}}`, "infiniband", "pkey", "0x10"},
		{"no-pkey", `{"id":"no-pkey","type":"infiniband","infiniband":{"partition":"p"}}`, "infiniband", "pkey", ""},
		{"no-vlan", `{"id":"no-vlan","type":"evpn","evpn":{"type":"l3vpn"}}`, "vlan", "id", ""},
	} {
		if code, out := in(t, s.createNetwork, http.MethodPost, "r", "p", nil, tc.body); code != http.StatusCreated {
			t.Fatalf("%s: create: %d %v", tc.name, code, out)
		}
		_, got := in(t, s.getNetwork, http.MethodGet, "r", "p", map[string]string{"id": tc.name}, "")
		value := ""
		if block, ok := got[tc.block].(map[string]any); ok {
			if v, ok := block[tc.key].(string); ok {
				value = v
			}
		}
		if value != tc.want {
			t.Errorf("%s: %s.%s = %q, want %q (read %v)", tc.name, tc.block, tc.key, value, tc.want, got)
		}
	}
}

// API v1.3.0 takes a subnet's addressPool only as a pool's URI.
func TestASubnetWithABarePoolIDIs422(t *testing.T) {
	s := newState()
	in(t, s.createNetwork, http.MethodPost, "r", "p", nil, `{"id":"n","type":"evpn","evpn":{"type":"l2vpn"}}`)
	code, out := in(t, s.createSubnet, http.MethodPost, "r", "p", map[string]string{"networkId": "n"},
		`{"id":"x","addressPool":"tenant","prefixLength":24}`)
	e, ok := out["error"].(map[string]any)
	if !ok || code != http.StatusUnprocessableEntity || e["message"] != "validation: addressPool is not a valid AddressPool URI" {
		t.Errorf("a bare pool id: %d %v, want 422 saying it isn't a valid AddressPool URI", code, out)
	}
}

// A pool with no reservation grows only from zero nodes and never shrinks.
func TestAnUnreservedPoolScalesOnlyFromZero(t *testing.T) {
	pools := map[string]int{"empty": 0, "one": 1}
	for _, tc := range []struct {
		pool   string
		count  int
		admits bool
	}{
		{"empty", 2, true},
		{"one", 2, false},
		{"one", 0, false},
	} {
		msg := unreservedScale(pools, tc.pool, tc.count)
		if (msg == "") != tc.admits {
			t.Errorf("%s to %d: %q, want admitted %v", tc.pool, tc.count, msg, tc.admits)
		}
	}
}

// API v1.3.0 keys a cluster's VPC by owner kind, owner uid and schema entry,
// generates the network and subnet ids apart from the VPC's, and gives them
// the cluster's uid as clusterId.
func TestAClusterVPCIsKeyedByItsSchemaEntryAndItsChildrenAreGenerated(t *testing.T) {
	s := newState()
	clusterNamed(t, s, "c")
	sc := scope{"r", "p"}
	vpc := vpcOf(t, s, "p", "c")
	uid := uidFor(sc, "cluster", "c")
	o := s.scopes[sc]
	if o.vpcOwnedBy("cluster", uid, ownerVPCEntry) == nil || o.vpcOwnedBy("cluster", uid, "storage") != nil {
		t.Errorf("the VPC isn't found by its owner and entry alone")
	}
	if vpcIDFor("cluster", uid, "storage") == vpc {
		t.Errorf("two schema entries of one owner get the same VPC id %s", vpc)
	}
	network, subnet := ownedNetwork(t, s, sc, vpc)
	for _, id := range []string{network, subnet} {
		if strings.HasPrefix(id, vpc) {
			t.Errorf("%s is derived from the VPC id %s", id, vpc)
		}
	}
	_, got := in(t, s.getNetwork, http.MethodGet, "r", "p", map[string]string{"id": network}, "")
	if got["clusterId"] != uid {
		t.Errorf("the cluster's network names clusterId %v, want the cluster's uid %s", got["clusterId"], uid)
	}
}
