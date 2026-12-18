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

// effectiveVPCs returns the status and the IDs of the VPCs in the answer.
func effectiveVPCs(t *testing.T, s *state, kind, id string) (int, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/?objectKind="+kind+"&objectId="+id, nil)
	req.SetPathValue("region", "r")
	req.SetPathValue("project", "p")
	rec := httptest.NewRecorder()
	s.listSecurityGroupsEffective(rec, req)
	var out struct {
		VPCs []struct {
			ID string `json:"id"`
		} `json:"vpcs"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("%s %s: %d %s (%v)", kind, id, rec.Code, rec.Body, err)
	}
	ids := []string{}
	for _, v := range out.VPCs {
		ids = append(ids, v.ID)
	}
	return rec.Code, strings.Join(ids, ",")
}

// An effective-groups query names a VPC by the VPC's own id when its kind is
// vpc, and by the id of the VPC's owner otherwise. Neither answers the other.
func TestAnEffectiveQueryNamesAVPCByItsKind(t *testing.T) {
	s := newState()
	clusterNamed(t, s, "a")
	clusterNamed(t, s, "b")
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
	} {
		if status, got := effectiveVPCs(t, s, c.kind, c.id); status != c.status || got != c.want {
			t.Errorf("objectKind=%s objectId=%s answered %d with VPCs %q, want %d with %q", c.kind, c.id, status, got, c.status, c.want)
		}
	}
}
