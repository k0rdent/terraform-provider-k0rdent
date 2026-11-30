package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

// listOf and jsonOf read a decoded body, failing the test on a wrong shape.
func listOf(t *testing.T, v any) []any {
	t.Helper()
	l, ok := v.([]any)
	if !ok {
		t.Fatalf("%#v is not a list", v)
	}
	return l
}

func jsonOf(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// defaultGroupOf reads a VPC's default group id off its binding, which holds
// only that group until something else is bound. A test never writes the id
// out: upstream it's random.
func defaultGroupOf(t *testing.T, s *state, vpc string) string {
	t.Helper()
	code, out := call(t, s.getVPC, http.MethodGet, vpc, "")
	groups := listOf(t, out["securityGroups"])
	id, ok := "", len(groups) == 1
	if ok {
		id, ok = groups[0].(string)
	}
	if code != http.StatusOK || !ok {
		t.Fatalf("read %s: %d, securityGroups %v, want its one default group", vpc, code, groups)
	}
	return id
}

func clusterNamed(t *testing.T, s *state, id string) {
	t.Helper()
	if code, out := call(t, s.createCluster, http.MethodPost, "",
		`{"id":"`+id+`","clusterType":"/v1/regions/r/compute/cluster-types/gpu-training"}`); code != http.StatusCreated {
		t.Fatalf("create %s: %d %v", id, code, out)
	}
}

// vpcOf is the id of the VPC cluster's workflow made in region r, project
// p. The fake generates it as the platform does, so nothing can spell it.
func vpcOf(t *testing.T, s *state, project, cluster string) string {
	t.Helper()
	return ownedVPC(t, s, scope{"r", project}, "cluster", cluster)
}

// ownedVPC finds the VPC an owner's workflow made, the way the platform links
// them: by the owner's uid.
func ownedVPC(t *testing.T, s *state, sc scope, ownerKind, owner string) string {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.scopes[sc]
	if !ok {
		t.Fatalf("no scope %v", sc)
	}
	uid := ""
	switch ownerKind {
	case "cluster":
		if c, ok := o.clusters[at{id: owner}]; ok {
			uid = c.uid
		}
	case "instance_group":
		if g, ok := o.groups[at{id: owner}]; ok {
			uid = g.uid
		}
	}
	if uid == "" {
		uid = uidFor(sc, ownerKind, owner)
	}
	v := o.vpcOwnedBy(ownerKind, uid, ownerVPCEntry)
	if v == nil {
		t.Fatalf("%s %s in %v owns no VPC", ownerKind, owner, sc)
	}
	return v.id
}

// ownedNetwork finds the network and subnet a VPC's workflow made from the
// records the fake answers, by the VPC they attach to and their schema
// entries, as a client finds them: their ids are generated apart from the
// VPC's.
func ownedNetwork(t *testing.T, s *state, sc scope, vpc string) (network, subnet string) {
	t.Helper()
	_, list := in(t, s.listNetworks, http.MethodGet, sc.region, sc.project, nil, "")
	for _, row := range listOf(t, list["networks"]) {
		n := object(t, row)
		if n["vpc"] != ufoCRName(vpc) || n["schemaEntryId"] != "cluster-net" {
			continue
		}
		network = fmt.Sprint(n["id"])
		for _, sub := range listOf(t, n["subnets"]) {
			if object(t, sub)["schemaEntryId"] == "cluster-subnet" {
				subnet = fmt.Sprint(object(t, sub)["id"])
			}
		}
	}
	if network == "" || subnet == "" {
		t.Fatalf("VPC %s has no network and subnet from its workflow in %v", vpc, list["networks"])
	}
	return network, subnet
}

// The k0rdent API v1.3.0-rc.3's answer for a VPC's default group with two
// subnet prefixes, recorded on kind. Only the fields defaultGroup decides.
const rc3DefaultGroup = `{
  "displayName": "Default (vpc-57ces008g698sbe5hxh7wb90z4)",
  "description": "Platform-managed default security group for VPC vpc-57ces008g698sbe5hxh7wb90z4. Permits traffic between the VPC's subnet prefixes, in both directions, and nothing else. Not editable and cannot be deleted. To add rules, such as egress leaving the VPC, attach your own group to the cluster or instance group, or list it next to this group on the VPC: a VPC list without this group replaces it.",
  "ownerKind": "vpc", "ownerId": "e7aff1bc-e01d-4ce2-bf63-2361cc777830",
  "rules": {"ingress": [
    {"name":"intra-vpc-0","protocol":"any","action":"permit","sourcePrefix":"10.0.0.64/26","destinationPrefix":"10.0.0.64/26"},
    {"name":"intra-vpc-1","protocol":"any","action":"permit","sourcePrefix":"10.0.0.64/26","destinationPrefix":"10.210.0.0/24"},
    {"name":"intra-vpc-2","protocol":"any","action":"permit","sourcePrefix":"10.210.0.0/24","destinationPrefix":"10.0.0.64/26"},
    {"name":"intra-vpc-3","protocol":"any","action":"permit","sourcePrefix":"10.210.0.0/24","destinationPrefix":"10.210.0.0/24"}],
  "egress": [
    {"name":"intra-vpc-egress-0","protocol":"any","action":"permit","sourcePrefix":"0.0.0.0/0","destinationPrefix":"10.0.0.64/26"},
    {"name":"intra-vpc-egress-1","protocol":"any","action":"permit","sourcePrefix":"0.0.0.0/0","destinationPrefix":"10.210.0.0/24"}]},
  "ruleCount": 6,
  "state": "active"
}`

// What rc.3 made for those prefixes, given in another order and with one
// repeated, which it sorts and deduplicates.
func TestTheDefaultGroupIsRC3s(t *testing.T) {
	g := defaultGroup(&fakeVPC{id: "vpc-57ces008g698sbe5hxh7wb90z4", uid: "e7aff1bc-e01d-4ce2-bf63-2361cc777830"},
		[]string{"10.210.0.0/24", "10.0.0.64/26", "10.210.0.0/24"})

	var want, got map[string]any
	if err := json.Unmarshal([]byte(rc3DefaultGroup), &want); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(jsonOf(t, securityGroupJSON(g))), &got); err != nil {
		t.Fatal(err)
	}
	for key, w := range want {
		if !reflect.DeepEqual(got[key], w) {
			t.Errorf("%s = %v\nwant %v", key, got[key], w)
		}
	}
	if !regexp.MustCompile(`^vpc-57ces008g698sbe5hxh7wb90z4-[0-9a-f]{8}-default$`).MatchString(g.id) {
		t.Errorf("id = %q, want <vpc id>-<8 hex>-default", g.id)
	}
}

// Every VPC gets its own, bound to it and owned by it, with the rules for the
// one subnet the fake gives a VPC.
func TestEachVPCGetsItsOwnDefaultGroup(t *testing.T) {
	s := newState()
	clusterNamed(t, s, "a")
	clusterNamed(t, s, "b")
	vpcA := vpcOf(t, s, "p", "a")
	a, b := defaultGroupOf(t, s, vpcA), defaultGroupOf(t, s, vpcOf(t, s, "p", "b"))
	if a == b {
		t.Fatalf("both VPCs are bound to %q", a)
	}

	_, vpc := call(t, s.getVPC, http.MethodGet, vpcA, "")
	code, g := call(t, s.getSecurityGroup, http.MethodGet, a, "")
	if code != http.StatusOK || g["ownerKind"] != "vpc" || g["ownerId"] != vpc["uid"] {
		t.Fatalf("read %s: %d, ownerKind %v, ownerId %v, want vpc and %v", a, code, g["ownerKind"], g["ownerId"], vpc["uid"])
	}
	if want := "Platform-managed default security group for VPC " + vpcA + ". "; g["displayName"] != "Default ("+vpcA+")" ||
		!strings.HasPrefix(jsonOf(t, g["description"]), `"`+want) {
		t.Errorf("displayName %v, description %v", g["displayName"], g["description"])
	}
	// Keys sorted, as a map marshals.
	if got, want := jsonOf(t, g["rules"]), `{"egress":[{"action":"permit","destinationPrefix":"10.90.0.0/24","name":"intra-vpc-egress-0","protocol":"any","sourcePrefix":"0.0.0.0/0"}],`+
		`"ingress":[{"action":"permit","destinationPrefix":"10.90.0.0/24","name":"intra-vpc-0","protocol":"any","sourcePrefix":"10.90.0.0/24"}]}`; got != want {
		t.Errorf("rules = %s\nwant %s", got, want)
	}
	if g["ruleCount"] != float64(2) {
		t.Errorf("ruleCount = %v, want 2", g["ruleCount"])
	}

	// No group is called `default` any more.
	if code, _ := call(t, s.getSecurityGroup, http.MethodGet, "default", ""); code != http.StatusNotFound {
		t.Errorf("read default: %d, want 404", code)
	}
}

// On rc.4 a VPC with no subnet prefixes, as a cluster type with no
// networkSchema subnets makes, gets no default group, and an empty binding
// on it is refused instead of leaving it with no group.
func TestAVPCWithNoSubnetsHasNoDefaultGroup(t *testing.T) {
	s := newState()
	clusterNamed(t, s, "c-"+noSubnetsMarker)
	group(t, s, "mine")
	vpcID := vpcOf(t, s, "p", "c-"+noSubnetsMarker)
	_, vpc := call(t, s.getVPC, http.MethodGet, vpcID, "")
	if groups := listOf(t, vpc["securityGroups"]); len(groups) != 0 {
		t.Errorf("securityGroups = %v, want []", groups)
	}
	_, list := call(t, s.listSecurityGroups, http.MethodGet, "", "")
	for _, g := range listOf(t, list["securityGroups"]) {
		if m, ok := g.(map[string]any); !ok || m["ownerKind"] == "vpc" {
			t.Errorf("found a default group: %v", g)
		}
	}

	path := map[string]string{"id": vpcID}
	if code, out := in(t, s.setVPCSecurityGroups, http.MethodPost, "r", "p", path, `{"securityGroups":["mine"]}`); code != http.StatusAccepted {
		t.Fatalf("bind mine: %d %v", code, out)
	}
	settleIn(t, s.getVPC, "p", path)
	code, out := in(t, s.setVPCSecurityGroups, http.MethodPost, "r", "p", path, `{"securityGroups":[]}`)
	want := `{"code":409,"details":[{"message":"conflict: vpc \"` + vpcID + `\" has no default security group to fall ` +
		`back to, so its groups cannot be cleared; attach a group explicitly","reason":"CONFLICT_IN_USE"}],` +
		`"message":"conflict: vpc \"` + vpcID + `\" has no default security group to fall back to, so its groups ` +
		`cannot be cleared; attach a group explicitly","requestId":"` + fakeRequestID + `"}`
	if got := jsonOf(t, out["error"]); code != http.StatusConflict || got != want {
		t.Errorf("clear: %d %s\nwant 409 %s", code, got, want)
	}
}

// More than 16 distinct prefixes need over 256 intra-VPC rules, so rc.4 makes
// no default group for them either. 16 still gets one.
func TestADefaultGroupCoversAtMostSixteenPrefixes(t *testing.T) {
	prefixes := make([]string, 0, maxDefaultGroupPrefixes+1)
	for i := range maxDefaultGroupPrefixes {
		prefixes = append(prefixes, fmt.Sprintf("10.%d.0.0/24", i))
	}
	v := &fakeVPC{id: "vpc-many", uid: "u"}
	if g := defaultGroup(v, prefixes); g == nil || len(g.ingress) != 256 {
		t.Errorf("16 prefixes: %v, want a group with 256 ingress rules", g)
	}
	// A repeat isn't another prefix.
	if g := defaultGroup(v, append(prefixes, prefixes[0])); g == nil {
		t.Error("16 prefixes and a repeat: no group, want one")
	}
	if g := defaultGroup(v, append(prefixes, "10.99.0.0/24")); g != nil {
		t.Errorf("17 prefixes: %d ingress rules, want no group", len(g.ingress))
	}
}

// The contract: "Only VPCs on the `nico` fabric backend get one."
func TestAUfoVPCHasNoDefaultGroup(t *testing.T) {
	s := newState()
	clusterNamed(t, s, "c-"+ufoBackendMarker)
	_, vpc := call(t, s.getVPC, http.MethodGet, vpcOf(t, s, "p", "c-"+ufoBackendMarker), "")
	if groups := listOf(t, vpc["securityGroups"]); vpc["backend"] != "ufo" || len(groups) != 0 {
		t.Errorf("backend %v, securityGroups %v: want ufo and []", vpc["backend"], groups)
	}
	_, list := call(t, s.listSecurityGroups, http.MethodGet, "", "")
	if items := listOf(t, list["securityGroups"]); len(items) != 0 {
		t.Errorf("groups = %v, want none", items)
	}
}

// Recorded on v1.3.0-rc.3: `[]` puts the VPC's own default back, by id, in
// the 202 and on every read after. Another VPC's default is refused.
func TestAnEmptyBindingPutsTheVPCsOwnDefaultBack(t *testing.T) {
	s := newState()
	clusterNamed(t, s, "a")
	clusterNamed(t, s, "b")
	group(t, s, "mine")
	vpcA := vpcOf(t, s, "p", "a")
	a, b := defaultGroupOf(t, s, vpcA), defaultGroupOf(t, s, vpcOf(t, s, "p", "b"))
	vpc := map[string]string{"id": vpcA}

	code, out := in(t, s.setVPCSecurityGroups, http.MethodPost, "r", "p", vpc, `{"securityGroups":["`+b+`"]}`)
	want := `{"code":422,"message":"validation: security group \"` + b + `\" is the platform-managed default of a different VPC and ` +
		`cannot be attached to vpc \"` + vpcA + `\"; send an empty list to reinstate this VPC's own default","requestId":"` + fakeRequestID + `"}`
	if got := jsonOf(t, out["error"]); code != http.StatusUnprocessableEntity || got != want {
		t.Errorf("another VPC's default: %d %s\nwant 422 %s", code, got, want)
	}

	if code, out = in(t, s.setVPCSecurityGroups, http.MethodPost, "r", "p", vpc, `{"securityGroups":["mine","`+a+`"]}`); code != http.StatusAccepted {
		t.Fatalf("its own default beside a tenant group: %d %v", code, out)
	}
	settleIn(t, s.getVPC, "p", vpc)

	code, out = in(t, s.setVPCSecurityGroups, http.MethodPost, "r", "p", vpc, `{"securityGroups":[]}`)
	if got := jsonOf(t, out["securityGroups"]); code != http.StatusAccepted || got != `["`+a+`"]` {
		t.Fatalf("[]: %d %s, want 202 naming %s", code, got, a)
	}
	settleIn(t, s.getVPC, "p", vpc)
	if got := defaultGroupOf(t, s, vpcA); got != a {
		t.Errorf("read after []: %s, want %s", got, a)
	}

	// Its own default named on its own, rather than put back with [].
	if code, out = in(t, s.setVPCSecurityGroups, http.MethodPost, "r", "p", vpc, `{"securityGroups":["`+a+`"]}`); code != http.StatusAccepted {
		t.Errorf("its own default alone: %d %v, want 202", code, out)
	}
}

// "Removed only when its VPC is."
func TestADefaultGroupGoesWithItsVPC(t *testing.T) {
	s := newState()
	clusterNamed(t, s, "c")
	vpc := vpcOf(t, s, "p", "c")
	id := defaultGroupOf(t, s, vpc)
	s.mu.Lock()
	s.scopes[scope{"r", "p"}].dropVPC(vpc)
	s.mu.Unlock()
	if code, _ := call(t, s.getSecurityGroup, http.MethodGet, id, ""); code != http.StatusNotFound {
		t.Errorf("read %s after its VPC went: %d, want 404", id, code)
	}
}

// Recorded on v1.3.0-rc.7 on kind: a deleted cluster's networks leave the
// project's list with it.
func TestAClusterNetworkGoesWithTheCluster(t *testing.T) {
	s := newState()
	clusterNamed(t, s, "c")
	o := s.scopes[scope{"r", "p"}]
	if len(o.networks) != 1 || len(o.subnets) != 1 {
		t.Fatalf("cluster c made %d networks and %d subnets, want 1 and 1", len(o.networks), len(o.subnets))
	}
	s.mu.Lock()
	clusterKind.gone(o, o.clusters[at{id: "c"}])
	s.mu.Unlock()
	if len(o.networks) != 0 || len(o.subnets) != 0 {
		t.Errorf("after the cluster went: %d networks and %d subnets left, want none", len(o.networks), len(o.subnets))
	}
}

// On v1.3.0-rc.7 on kind, the project's network list holds no network for an
// instance group once the group is gone. The fake makes a network and a subnet
// for a group's VPC, as it does for a cluster's, so it has to drop both with
// the group for that list to match.
func TestAGroupNetworkGoesWithTheGroup(t *testing.T) {
	s := newState()
	activeGroup(t, s, "g")
	o := s.scopes[scope{"r", "p"}]
	if len(o.networks) != 1 || len(o.subnets) != 1 {
		t.Fatalf("group x made %d networks and %d subnets, want 1 and 1", len(o.networks), len(o.subnets))
	}
	s.mu.Lock()
	instanceGroupKind.gone(o, o.groups[at{id: "x"}])
	s.mu.Unlock()
	if len(o.networks) != 0 || len(o.subnets) != 0 {
		t.Errorf("after the group went: %d networks and %d subnets left, want none", len(o.networks), len(o.subnets))
	}
}

// Only the platform's own subnet goes with a cluster. A tenant's subnet,
// which createSubnet refuses under a cluster's network, would keep the
// network too, as a tenant network with a subnet in it is kept.
func TestAClusterTakesOnlyItsOwnSubnet(t *testing.T) {
	s := newState()
	clusterNamed(t, s, "c")
	o := s.scopes[scope{"r", "p"}]
	network, _ := ownedNetwork(t, s, scope{"r", "p"}, vpcOf(t, s, "p", "c"))
	o.subnets[at{network, "mine"}] = &fakeSubnet{id: "mine", network: network, state: "active"}
	s.mu.Lock()
	clusterKind.gone(o, o.clusters[at{id: "c"}])
	s.mu.Unlock()
	if _, ok := o.subnets[at{network, "mine"}]; !ok || len(o.subnets) != 1 {
		t.Errorf("after the cluster went: %d subnets, want only the tenant's", len(o.subnets))
	}
	if len(o.networks) != 1 {
		t.Errorf("after the cluster went: %d networks, want the one still holding a subnet", len(o.networks))
	}
}

// v1.3.0-rc.7: a cluster's network and subnet are the platform's, and every
// tenant write to them is a 409 CONFLICT_IMMUTABLE.
func TestATenantCantWriteToAClusterNetwork(t *testing.T) {
	s := newState()
	clusterNamed(t, s, "c")
	network, subnet := ownedNetwork(t, s, scope{"r", "p"}, vpcOf(t, s, "p", "c"))
	for name, tt := range map[string]struct {
		h    http.HandlerFunc
		verb string
		path map[string]string
		body string
		want string
	}{
		"create a subnet": {s.createSubnet, http.MethodPost, map[string]string{"networkId": network},
			`{"id":"mine","addressPool":"/v1/regions/us-texas-1/networking/address-pools/tenant","prefixLength":28}`, "does not accept tenant subnets"},
		"delete its subnet": {s.deleteSubnet, http.MethodDelete, map[string]string{"networkId": network, "id": subnet},
			"", "cannot be deleted by tenants"},
		"update the network": {s.updateNetwork, http.MethodPatch, map[string]string{"id": network},
			`{"description":"x"}`, "cannot be modified"},
		"delete the network": {s.deleteNetwork, http.MethodDelete, map[string]string{"id": network},
			"", "cannot be deleted"},
	} {
		code, out := in(t, tt.h, tt.verb, "r", "p", tt.path, tt.body)
		if got := jsonOf(t, out["error"]); code != http.StatusConflict || detailReason(out) != "CONFLICT_IMMUTABLE" ||
			!strings.Contains(got, tt.want) {
			t.Errorf("%s: %d %s, want 409 CONFLICT_IMMUTABLE saying %q", name, code, got, tt.want)
		}
	}
	o := s.scopes[scope{"r", "p"}]
	if len(o.networks) != 1 || len(o.subnets) != 1 {
		t.Errorf("after the refused writes: %d networks and %d subnets, want 1 and 1", len(o.networks), len(o.subnets))
	}
}

// Recorded on v1.3.0-rc.3: a default group can't be changed or deleted, and
// the delete is refused as immutable even though its VPC holds it.
func TestADefaultGroupRefusesWrites(t *testing.T) {
	s := newState()
	clusterNamed(t, s, "c")
	id := defaultGroupOf(t, s, vpcOf(t, s, "p", "c"))
	for _, tt := range []struct {
		name string
		h    http.HandlerFunc
		verb string
		body string
		want string
	}{
		{"PATCH", s.updateSecurityGroup, http.MethodPatch, `{"description":"x"}`, "cannot be modified; attach your own group to the VPC instead"},
		{"DELETE", s.deleteSecurityGroup, http.MethodDelete, "", "cannot be deleted or modified; attach your own security group"},
	} {
		code, out := call(t, tt.h, tt.verb, id, tt.body)
		if got := jsonOf(t, out["error"]); code != http.StatusConflict || !strings.Contains(got, tt.want) ||
			!strings.Contains(got, `"reason":"CONFLICT_IMMUTABLE"`) {
			t.Errorf("%s: %d %s, want 409 CONFLICT_IMMUTABLE saying %q", tt.name, code, got, tt.want)
		}
	}
	if _, g := call(t, s.getSecurityGroup, http.MethodGet, id, ""); g["state"] != "active" || g["description"] == "x" {
		t.Errorf("after the refused writes: state %v, description %v", g["state"], g["description"])
	}
}

// Recorded on v1.3.0-rc.3: an unknown id is reported before another VPC's
// default in the same list.
func TestABindingReportsUnknownIDsFirst(t *testing.T) {
	s := newState()
	clusterNamed(t, s, "a")
	clusterNamed(t, s, "b")
	b := defaultGroupOf(t, s, vpcOf(t, s, "p", "b"))
	code, out := in(t, s.setVPCSecurityGroups, http.MethodPost, "r", "p", map[string]string{"id": vpcOf(t, s, "p", "a")},
		`{"securityGroups":["`+b+`","nope","gone"]}`)
	want := `{"code":422,"message":"validation: unknown security group(s): nope, gone","requestId":"` + fakeRequestID + `"}`
	if got := jsonOf(t, out["error"]); code != http.StatusUnprocessableEntity || got != want {
		t.Errorf("%d %s\nwant 422 %s", code, got, want)
	}
}

// The VPC id is cut to keep the group's id a valid name, never the random
// part or the suffix.
func TestALongVPCIDStillMakesAValidName(t *testing.T) {
	g := defaultGroup(&fakeVPC{id: "vpc-" + strings.Repeat("a", 41) + "-" + strings.Repeat("b", 20)}, []string{"10.0.0.0/24"})
	if len(g.id) > 63 || !regexp.MustCompile(`^vpc-a+-[0-9a-f]{8}-default$`).MatchString(g.id) {
		t.Errorf("id = %q (%d characters), want at most 63 ending in -<8 hex>-default", g.id, len(g.id))
	}
}

// A VPC's id is generated as API v1.3.0 generates one: `vpc-` and 26 base32
// characters, with nothing of its owner's id in it. Its owner is named only by
// `ownerKind` and `ownerId`, the owner's uid, and an owner made again under the
// same id gets a VPC with another id.
func TestAVPCIDIsGeneratedAndLinkedByTheOwnersUID(t *testing.T) {
	s := newState()
	clusterNamed(t, s, "c")
	id := vpcOf(t, s, "p", "c")
	if !regexp.MustCompile(`^vpc-[0-9a-hjkmnp-tv-z]{26}$`).MatchString(id) || strings.Contains(id, "-c-") {
		t.Fatalf("VPC id %q, want vpc- and 26 base32 characters", id)
	}
	_, c := call(t, s.getCluster, http.MethodGet, "c", "")
	_, vpc := call(t, s.getVPC, http.MethodGet, id, "")
	if vpc["ownerKind"] != "cluster" || vpc["ownerId"] != c["uid"] {
		t.Errorf("ownerKind %v, ownerId %v, want cluster and %v", vpc["ownerKind"], vpc["ownerId"], c["uid"])
	}
	if code, _ := call(t, s.getVPC, http.MethodGet, "vpc-c", ""); code != http.StatusNotFound {
		t.Errorf("vpc-c: %d, want 404, as no VPC is named after its owner", code)
	}

	s.mu.Lock()
	o := s.scopes[scope{"r", "p"}]
	clusterKind.gone(o, o.clusters[at{id: "c"}])
	delete(o.clusters, at{id: "c"})
	s.mu.Unlock()
	if len(o.vpcs) != 0 {
		t.Fatalf("after the cluster went: %d VPCs, want none", len(o.vpcs))
	}
	clusterNamed(t, s, "c")
	if again := vpcOf(t, s, "p", "c"); again == id {
		t.Errorf("the cluster made again got the same VPC id %s", id)
	}
}
