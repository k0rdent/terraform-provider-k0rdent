package fake

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A group's rules are checked ingress first and then egress, each rule for
// its protocol, then its ports, then its action, and the count after them
// all. A provider's plan-time check is written against the first of these.
func TestGroupRulesAreRefusedForTheirFirstFault(t *testing.T) {
	s := newState()
	const (
		good     = `{"protocol":"tcp","action":"permit","sourcePrefix":"a","destinationPrefix":"b"}`
		protocol = `{"protocol":"gre","action":"allow","sourcePrefix":"a","destinationPrefix":"b"}`
		ports    = `{"protocol":"icmp","action":"allow","sourcePrefix":"a","destinationPrefix":"b","sourcePortRange":"1"}`
		action   = `{"protocol":"udp","action":"allow","sourcePrefix":"a","destinationPrefix":"b"}`
	)
	for name, c := range map[string]struct{ ingress, egress, want string }{
		"a protocol before its action":       {protocol, good, "protocol must be tcp, udp, icmp, icmp6 or any, got gre"},
		"a port on icmp before its action":   {ports, good, "a port range is not valid on protocol icmp"},
		"ingress before egress":              {action, protocol, "action must be permit or deny, got allow"},
		"a later ingress rule before egress": {good + "," + ports, protocol, "a port range is not valid on protocol icmp"},
		"an egress rule":                     {good, good + "," + action, "action must be permit or deny, got allow"},
		"a rule before the count":            {strings.Repeat(good+",", 256) + action, good, "action must be permit or deny, got allow"},
		"only the count":                     {strings.Repeat(good+",", 255) + good, good, "a security group holds at most 256 rules"},
	} {
		code, out := call(t, s.createSecurityGroup, http.MethodPost, "",
			`{"rules":{"ingress":[`+c.ingress+`],"egress":[`+c.egress+`]}}`)
		if code != http.StatusUnprocessableEntity || errorMessage(out) != c.want {
			t.Errorf("%s: %d %q, want 422 %q", name, code, errorMessage(out), c.want)
		}
	}
}

// "80-80" is stored as "80" on either port, a real range is kept as sent, and
// a port left out stays out: an icmp rule with none is still accepted.
func TestARulesPortsAreStoredNormalized(t *testing.T) {
	s := newState()
	code, out := call(t, s.createSecurityGroup, http.MethodPost, "", `{"rules":{"ingress":[
		{"protocol":"tcp","action":"permit","sourcePrefix":"a","destinationPrefix":"b","sourcePortRange":"80-80","destinationPortRange":"443-443"},
		{"protocol":"udp","action":"deny","sourcePrefix":"a","destinationPrefix":"b","destinationPortRange":"1-2"}],
		"egress":[{"protocol":"icmp","action":"permit","sourcePrefix":"a","destinationPrefix":"b"}]}}`)
	const want = `{"egress":[{"action":"permit","destinationPrefix":"b","protocol":"icmp","sourcePrefix":"a"}],` +
		`"ingress":[{"action":"permit","destinationPortRange":"443","destinationPrefix":"b","protocol":"tcp","sourcePortRange":"80","sourcePrefix":"a"},` +
		`{"action":"deny","destinationPortRange":"1-2","destinationPrefix":"b","protocol":"udp","sourcePrefix":"a"}]}`
	if got := jsonOf(t, out["rules"]); code != http.StatusCreated || got != want {
		t.Errorf("%d %s\nwant 201 %s", code, got, want)
	}
}

// TestARulesOtherSpellingsAreStoredNormalized checks that the fake treats an
// empty rule name as absent and returns prefixes and ports in canonical form.
func TestARulesOtherSpellingsAreStoredNormalized(t *testing.T) {
	s := newState()
	code, out := call(t, s.createSecurityGroup, http.MethodPost, "", `{"rules":{"ingress":[
		{"name":"","protocol":"tcp","action":"permit","sourcePrefix":"2001:DB8:0::/32","destinationPrefix":"0::/0","sourcePortRange":"0080","destinationPortRange":"01-0002"}],
		"egress":[]}}`)
	const want = `{"egress":[],"ingress":[{"action":"permit","destinationPortRange":"1-2","destinationPrefix":"::/0",` +
		`"protocol":"tcp","sourcePortRange":"80","sourcePrefix":"2001:db8::/32"}]}`
	if got := jsonOf(t, out["rules"]); code != http.StatusCreated || got != want {
		t.Errorf("%d %s\nwant 201 %s", code, got, want)
	}
}

func effectiveQuery(t *testing.T, s *state, kind, id string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/?objectKind="+kind+"&objectId="+id, nil)
	req.SetPathValue("region", "r")
	req.SetPathValue("project", "p")
	rec := httptest.NewRecorder()
	s.listSecurityGroupsEffective(rec, req)
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("%s %s: %d %s (%v)", kind, id, rec.Code, rec.Body, err)
	}
	return rec.Code, out
}

// effectiveVPCs returns the status and the IDs of the VPCs in the answer.
func effectiveVPCs(t *testing.T, s *state, kind, id string) (int, string) {
	t.Helper()
	code, out := effectiveQuery(t, s, kind, id)
	if code != http.StatusOK {
		return code, ""
	}
	ids := []string{}
	for _, row := range listOf(t, out["vpcs"]) {
		id, ok := object(t, row)["id"].(string)
		if !ok {
			t.Fatalf("VPC id has type %T, want string", object(t, row)["id"])
		}
		ids = append(ids, id)
	}
	return code, strings.Join(ids, ",")
}

// An effective-groups query names a VPC by the VPC's own id when its kind is
// vpc, and by the id of the VPC's owner otherwise. Neither answers the other.
func TestAnEffectiveQueryNamesAVPCByItsKind(t *testing.T) {
	s := newState()
	clusterNamed(t, s, "a")
	clusterNamed(t, s, "b")
	s.scopes[scope{"r", "p"}].groups[at{id: "empty"}] = &instanceGroup{id: "empty", uid: "00000000-0000-4000-8000-000000000001"}
	for _, c := range []struct {
		kind, id, want string
		status         int
	}{
		{"vpc", "vpc-a", "vpc-a", http.StatusOK},
		{"cluster", "a", "vpc-a", http.StatusOK},
		{"cluster", "b", "vpc-b", http.StatusOK},
		{"vpc", "a", "", http.StatusNotFound},
		{"cluster", "vpc-a", "", http.StatusNotFound},
		{"vpc", "vpc-zz", "", http.StatusNotFound},
		{"instance_group", "empty", "", http.StatusOK},
	} {
		if status, got := effectiveVPCs(t, s, c.kind, c.id); status != c.status || got != c.want {
			t.Errorf("objectKind=%s objectId=%s answered %d with VPCs %q, want %d with %q", c.kind, c.id, status, got, c.status, c.want)
		}
	}
}

func TestAnEffectiveQueryRequiresTheNamedOwnerKind(t *testing.T) {
	s := newState()
	activeGroup(t, s, "group")
	if code, out := effectiveQuery(t, s, "cluster", "x"); code != http.StatusNotFound {
		t.Fatalf("cluster x has only an instance group with that ID: %d %v, want 404", code, out)
	}
	if code, got := effectiveVPCs(t, s, "instance_group", "x"); code != http.StatusOK || got != "vpc-x" {
		t.Fatalf("instance group x answered VPCs %q, want vpc-x", got)
	}

	clusterNamed(t, s, "x")
	if code, got := effectiveVPCs(t, s, "instance_group", "x"); code != http.StatusOK || got != "vpc-x" {
		t.Fatalf("instance group x lost its VPC after the colliding cluster create: %q", got)
	}
	if code, got := effectiveVPCs(t, s, "cluster", "x"); code != http.StatusOK || got != "vpc-cluster-x" {
		t.Fatalf("cluster x answered VPCs %q, want vpc-cluster-x", got)
	}
	var cluster map[string]any
	for range settleAfter + 2 {
		_, cluster = call(t, s.getCluster, http.MethodGet, "x", "")
	}
	if cluster["state"] != "active" {
		t.Fatalf("cluster never became active: %v", cluster)
	}
	if code, out := call(t, s.deleteCluster, http.MethodDelete, "x", ""); code != http.StatusNoContent {
		t.Fatalf("delete cluster: %d %v, want 204", code, out)
	}
	var code int
	for range settleAfter + 2 {
		code, _ = call(t, s.getCluster, http.MethodGet, "x", "")
	}
	if code != http.StatusNotFound {
		t.Fatalf("cluster still answers %d after teardown, want 404", code)
	}
	if code, got := effectiveVPCs(t, s, "instance_group", "x"); code != http.StatusOK || got != "vpc-x" {
		t.Fatalf("cluster teardown removed the instance group's VPC: %q", got)
	}
}

func TestVPCNamesAvoidCollisions(t *testing.T) {
	t.Run("fallback is taken", func(t *testing.T) {
		s := newState()
		clusterNamed(t, s, "cluster-x")
		activeGroup(t, s, "group")
		clusterNamed(t, s, "x")
		if code, got := effectiveVPCs(t, s, "cluster", "cluster-x"); code != http.StatusOK || got != "vpc-cluster-x" {
			t.Errorf("the first cluster lost its VPC: %q", got)
		}
		if code, got := effectiveVPCs(t, s, "cluster", "x"); code != http.StatusOK || got != "vpc-cluster-x-2" {
			t.Errorf("the new cluster got VPC %q, want the free fallback", got)
		}
	})
	t.Run("instance group fallback", func(t *testing.T) {
		s := newState()
		clusterNamed(t, s, "x")
		activeGroup(t, s, "group")
		if code, got := effectiveVPCs(t, s, "instance_group", "x"); code != http.StatusOK || got != "vpc-instance-group-x" {
			t.Errorf("instance group fallback = %q, want a valid resource ID", got)
		}
	})
}

func TestEffectiveGroupsChecksOwnerKind(t *testing.T) {
	s := newState()
	clusterNamed(t, s, "mine")
	req := httptest.NewRequest(http.MethodGet, "/?objectKind=instance_group&objectId=mine", nil)
	req.SetPathValue("region", "r")
	req.SetPathValue("project", "p")
	rec := httptest.NewRecorder()
	s.listSecurityGroupsEffective(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Errorf("instance_group mine with only a cluster named mine answered %d, want 404: %s", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), "vpc-mine") {
		t.Errorf("the wrong owner kind returned the cluster's VPC: %s", rec.Body)
	}
}

func TestReviewClusterDeletePreservesGroupVPC(t *testing.T) {
	s := newState()
	clusterNamed(t, s, "mine")
	o := s.scopes[scope{"r", "p"}]
	group := &instanceGroup{id: "mine", uid: uidFor(o.scope, "instance_group", "mine"), state: "active"}
	o.groups[at{id: "mine"}] = group
	o.vpcForOwner("instance_group", group.id, group.uid)

	clusterKind.gone(o, o.clusters[at{id: "mine"}])
	survived := false
	for _, vpc := range o.vpcs {
		if vpc.ownerKind == "instance_group" && vpc.ownerUID == group.uid {
			survived = true
		}
	}
	if !survived {
		t.Error("group VPC survived cluster teardown=false")
	}
}

func TestReviewEffectiveGroupsObjectUID(t *testing.T) {
	s := newState()
	clusterNamed(t, s, "mine")
	o := s.scopes[scope{"r", "p"}]
	cluster := o.clusters[at{id: "mine"}]
	req := httptest.NewRequest(http.MethodGet, "/?objectKind=cluster&objectId=mine", nil)
	req.SetPathValue("region", "r")
	req.SetPathValue("project", "p")
	rec := httptest.NewRecorder()
	s.listSecurityGroupsEffective(rec, req)
	var out struct {
		Object struct {
			UID string `json:"uid"`
		} `json:"object"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Object.UID != cluster.uid {
		t.Errorf("object UID = %q, want resolved cluster UID %q", out.Object.UID, cluster.uid)
	}
}
