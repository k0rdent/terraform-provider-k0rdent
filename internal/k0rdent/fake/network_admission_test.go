package fake

import (
	"net/http"
	"testing"
)

// The fake answers a request wrong in several ways for one of them, the same
// one every time, and a provider's error handling is written against that
// one. These tests hold which: the order each create and the binding check
// in, across the fields, the parent and the object's own state.

type refusedRequest struct {
	name    string
	path    map[string]string
	body    string
	status  int
	message string
}

func checkRefusals(t *testing.T, h http.HandlerFunc, cases []refusedRequest) {
	t.Helper()
	for _, c := range cases {
		code, out := in(t, h, http.MethodPost, "r", "p", c.path, c.body)
		if code != c.status || errorMessage(out) != c.message {
			t.Errorf("%s: %d %q, want %d %q", c.name, code, errorMessage(out), c.status, c.message)
		}
	}
}

// A network's type is one of three, and only an evpn network needs its block.
// Both are checked before the id is, so a taken id doesn't hide either.
func TestANetworkCreateChecksItsTypeThenItsEvpnBlock(t *testing.T) {
	s := newState()
	if code, out := in(t, s.createNetwork, http.MethodPost, "r", "p", nil, `{"id":"n","type":"infiniband"}`); code != http.StatusCreated {
		t.Fatalf("an infiniband network with no block: %d %v", code, out)
	}
	const needsType = "evpn.type is required on an evpn network"
	checkRefusals(t, s.createNetwork, []refusedRequest{
		{"an unknown type on a taken id", nil, `{"id":"n","type":"mesh","evpn":{}}`,
			http.StatusUnprocessableEntity, "type must be evpn, infiniband or nvlink, got mesh"},
		{"no type", nil, `{}`, http.StatusUnprocessableEntity, "type must be evpn, infiniband or nvlink, got "},
		{"evpn with no block on a taken id", nil, `{"id":"n","type":"evpn"}`, http.StatusBadRequest, needsType},
		{"evpn with an empty type", nil, `{"type":"evpn","evpn":{"type":""}}`, http.StatusBadRequest, needsType},
		{"only the id taken", nil, `{"id":"n","type":"nvlink"}`, http.StatusConflict, "a network named n already exists"},
	})
}

// A subnet's fields are checked in the order required, resolvable, in the
// pool's bounds, and all of them before its network is looked up.
func TestASubnetCreateIsRefusedForItsFirstFault(t *testing.T) {
	s := newState()
	if code, out := in(t, s.createNetwork, http.MethodPost, "r", "p", nil, `{"id":"n","type":"nvlink"}`); code != http.StatusCreated {
		t.Fatalf("network: %d %v", code, out)
	}
	n, missing := map[string]string{"networkId": "n"}, map[string]string{"networkId": "zz"}
	checkRefusals(t, s.createSubnet, []refusedRequest{
		{"no pool and no length", n, `{}`, http.StatusBadRequest, "addressPool is required"},
		{"an unknown pool and a length no pool takes", n, `{"addressPool":"/v1/regions/r/networking/address-pools/nope","prefixLength":99}`,
			http.StatusUnprocessableEntity, "addressPool does not resolve in this region: /v1/regions/r/networking/address-pools/nope"},
		{"a length out of bounds under a missing network", missing, `{"addressPool":"/v1/regions/r/networking/address-pools/tenant","prefixLength":99}`,
			http.StatusUnprocessableEntity, "prefixLength 99 is outside pool tenant's range of 16 to 28"},
		{"only the network missing", missing, `{"addressPool":"/v1/regions/r/networking/address-pools/tenant","prefixLength":24}`,
			http.StatusNotFound, `not found: network "zz"`},
	})
}

// A peering's body is checked before its VPC is looked up, a server-owned
// field before the missing remote, and the remote before the VPC's lock: a
// marked create refused for its remote still loses the lock when it's sent
// again with a good one.
func TestAPeeringCreateIsRefusedForItsFirstFault(t *testing.T) {
	s := newState()
	clusterInP(t, s)
	vpc, missing := map[string]string{"vpcId": "vpc-c"}, map[string]string{"vpcId": "vpc-zz"}
	const own, marked = "/v1/regions/r/projects/p/networking/vpcs/", `{"id":"p-` + vpcLockLostMarker + `","remoteVpc":"`
	const shape = "remoteVpc must be /v1/regions/{region}/projects/{project}/networking/vpcs/{id}, in this VPC's region"
	checkRefusals(t, s.createVPCPeering, []refusedRequest{
		{"a server-owned field and no remote", vpc, `{"state":"active"}`,
			http.StatusBadRequest, "state is server-owned and is rejected on create, not ignored"},
		{"no remote under a missing VPC", missing, `{}`, http.StatusBadRequest, "remoteVpc is required"},
		{"only the VPC missing", missing, `{"remoteVpc":"` + own + `vpc-c"}`, http.StatusNotFound, `not found: vpc "vpc-zz"`},
		{"a marked id and a bare remote", vpc, marked + `vpc-d"}`, http.StatusUnprocessableEntity, shape},
		{"a marked id and the local VPC", vpc, marked + own + `vpc-c"}`,
			http.StatusUnprocessableEntity, "remoteVpc must not be the local VPC"},
		{"a marked id and a remote that isn't there", vpc, marked + own + `vpc-gone"}`,
			http.StatusUnprocessableEntity, `validation: remoteVpc "vpc-gone" not found in project "p"`},
		{"the marked id's first send with a good remote", vpc, marked + `/v1/regions/r/projects/q/networking/vpcs/vpc-c"}`,
			http.StatusServiceUnavailable, "service temporarily unavailable"},
	})
}

// A binding is refused for its VPC before its groups: a missing securityGroups
// before a missing VPC, the backend before an unknown id, and a change in
// flight before one too.
func TestABindingIsRefusedForItsVPCBeforeItsGroups(t *testing.T) {
	s := newState()
	clusterNamed(t, s, "a")
	clusterNamed(t, s, "b-"+ufoBackendMarker)
	a := map[string]string{"id": "vpc-a"}
	const unknown = `{"securityGroups":["nope"]}`
	checkRefusals(t, s.setVPCSecurityGroups, []refusedRequest{
		{"no list on a missing VPC", map[string]string{"id": "vpc-zz"}, `{}`,
			http.StatusUnprocessableEntity, "securityGroups is required; omitting it is not read as 'change nothing'"},
		{"an unknown id on a ufo VPC", map[string]string{"id": "vpc-b-" + ufoBackendMarker}, unknown,
			http.StatusConflict, "the VPC is not on a fabric backend that carries security groups"},
		{"an unknown id on a settled VPC", a, unknown, http.StatusUnprocessableEntity, "validation: unknown security group(s): nope"},
	})
	if code, out := in(t, s.setVPCSecurityGroups, http.MethodPost, "r", "p", a, `{"securityGroups":[]}`); code != http.StatusAccepted {
		t.Fatalf("binding: %d %v", code, out)
	}
	checkRefusals(t, s.setVPCSecurityGroups, []refusedRequest{{"an unknown id while updating", a, unknown, http.StatusConflict,
		"the VPC already has a binding change in flight, so wait for it to settle and retry"}})
}

// Of several other VPCs' defaults in one binding, the first sent is the one
// the refusal names.
func TestABindingNamesTheFirstOtherVPCsDefault(t *testing.T) {
	s := newState()
	for _, id := range []string{"a", "b", "c"} {
		clusterNamed(t, s, id)
	}
	b, c := defaultGroupOf(t, s, "vpc-b"), defaultGroupOf(t, s, "vpc-c")
	named := func(group string) string {
		return "validation: security group \"" + group + "\" is the platform-managed default of a different VPC and " +
			"cannot be attached to vpc \"vpc-a\"; send an empty list to reinstate this VPC's own default"
	}
	a := map[string]string{"id": "vpc-a"}
	checkRefusals(t, s.setVPCSecurityGroups, []refusedRequest{
		{"b then c", a, `{"securityGroups":["` + b + `","` + c + `"]}`, http.StatusUnprocessableEntity, named(b)},
		{"c then b", a, `{"securityGroups":["` + c + `","` + b + `"]}`, http.StatusUnprocessableEntity, named(c)},
	})
}
