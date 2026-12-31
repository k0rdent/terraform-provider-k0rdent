package fake

import (
	"fmt"
	"net/http"
	"testing"
)

// Hardware runs in November 2026, on API v1.3.0 and v1.3.1-dev.1, recorded
// these shapes. The v1.3.2 contract still has every field.

// A pool names its reservation from the first progress report on. The phase and
// the fired hosts are there only while the operation runs.
func TestAnInstanceGroupPoolReportsItsReservation(t *testing.T) {
	s := newState()
	const group = "x"
	body := `{"id":"` + group + `","clusterType":"` + inferenceRef + `/versions/` + inferenceV2 + `","displayName":"` + createsSlowly + `","nodePools":[{"nodePool":"workers","size":2}]}`
	code, created := in(t, s.createInstanceGroup, http.MethodPost, "r", "p", nil, body)
	if code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, created)
	}
	if pool := poolsOf(t, created)["workers"]; pool["reservationId"] != nil || pool["reservationPhase"] != nil || pool["hostsFired"] != nil {
		t.Errorf("the create already answers a reservation: %v", pool)
	}
	var phases []any
	var id any
	var final map[string]any
	for range slowReads + 5 {
		_, out := in(t, s.getInstanceGroup, http.MethodGet, "r", "p", map[string]string{"id": group}, "")
		pool := poolsOf(t, out)["workers"]
		if out["state"] != "creating" {
			final = out
			break
		}
		if id = pool["reservationId"]; id == nil || pool["hostsFired"] != float64(2) {
			t.Errorf("in flight: %v", pool)
		}
		if len(phases) == 0 || phases[len(phases)-1] != pool["reservationPhase"] {
			phases = append(phases, pool["reservationPhase"])
		}
	}
	if len(phases) != 2 || phases[0] != "acquiring" || phases[1] != "reserved" {
		t.Errorf("phases %v, want acquiring then reserved", phases)
	}
	code, list := in(t, func(w http.ResponseWriter, r *http.Request) {
		r.URL.RawQuery = "limit=200"
		s.listInstances(w, r)
	}, http.MethodGet, "r", "p", nil, "")
	if code != http.StatusOK {
		t.Fatalf("list instances: %d %v", code, list)
	}
	if err := checkGroupReservation(t, group, final, listOf(t, list["instances"]), id); err != nil {
		t.Error(err)
	}
}

func checkGroupReservation(t *testing.T, group string, final map[string]any, hosts []any, id any) error {
	t.Helper()
	if final["state"] != "active" {
		return fmt.Errorf("group did not settle as active: %v", final)
	}
	pool := poolsOf(t, final)["workers"]
	if id == nil || pool["reservationId"] != id || pool["reservationPhase"] != nil || pool["hostsFired"] != nil {
		return fmt.Errorf("settled pool %v, want reservation %v and nothing in flight", pool, id)
	}
	count := 0
	for _, row := range hosts {
		host := object(t, row)
		if host["instanceGroupId"] != group || host["nodePool"] != "workers" {
			continue
		}
		count++
		if host["reservationUuid"] != id {
			return fmt.Errorf("a host of the group has reservation %v, want the pool's %v", host["reservationUuid"], id)
		}
	}
	if count != 2 {
		return fmt.Errorf("the group's workers pool has %d hosts, want 2", count)
	}
	return nil
}

func TestAProvisionedHostAnswersItsInventoryAndHealth(t *testing.T) {
	s := newState()
	activeGroup(t, s, "group")
	_, list := in(t, s.listInstances, http.MethodGet, "r", "p", nil, "")
	rows := listOf(t, list["instances"])
	if len(rows) == 0 {
		t.Fatal("no hosts")
	}
	host := object(t, rows[0])
	health := object(t, host["health"])
	if reason, ok := health["reason"]; !ok || reason != nil || health["observedAt"] == nil || health["expiresAt"] == nil {
		t.Errorf("health = %v, want both times and a null reason", health)
	}
	inventory := object(t, host["inventory"])
	for part, fields := range map[string][]string{
		"cpu":             {"model", "sockets", "vendor"},
		"gpu":             {"count", "family", "model", "vendor", "vramGiB"},
		"internalStorage": {"bootDeviceSizeGiB", "nvmeDeviceSizeGiB", "nvmeDevices"},
		"nics":            {"ethernet", "infiniband"},
		"ram":             {"totalGiB"},
	} {
		have, ok := inventory[part].(map[string]any)
		if !ok {
			t.Errorf("no inventory.%s: %v", part, inventory)
			continue
		}
		for _, field := range fields {
			if have[field] == nil {
				t.Errorf("inventory.%s has no %s: %v", part, field, have)
			}
		}
	}
	devices := map[any]map[string]any{}
	layout, _ := inventory["pciDevicesLayout"].([]any)
	for _, row := range layout {
		device := object(t, row)
		devices[device["device_category"]] = device
	}
	for _, field := range []string{"description", "device", "guid", "numa_node", "path", "slot", "vendor"} {
		if devices["infiniband"][field] == nil {
			t.Errorf("the InfiniBand device has no %s: %v", field, devices["infiniband"])
		}
	}
	for _, field := range []string{"is_dpu", "is_primary_dpu", "mac_address"} {
		if devices["ethernet"][field] == nil {
			t.Errorf("the Ethernet device has no %s: %v", field, devices["ethernet"])
		}
	}
}

// The platform warns about a rule that can't match, on a group in any state,
// and a failure's own reason comes first.
func TestAGroupThatMixesAddressFamiliesSaysSo(t *testing.T) {
	s := newState()
	rule := func(src, dst string) string {
		return `{"protocol":"any","action":"permit","sourcePrefix":"` + src + `","destinationPrefix":"` + dst + `"}`
	}
	const remedy = "IPv4 and IPv6 prefixes and can never match traffic; set sourcePrefix and destinationPrefix to the same address family"
	for _, tc := range []struct{ id, rules, want string }{
		{"plain", rule("10.0.0.0/8", "10.0.0.0/8"), ""},
		{"one", rule("10.0.0.0/8", "10.0.0.0/8") + "," + rule("fd00::/8", "10.0.0.0/8"), "rule at ingress[1] mixes " + remedy},
		{"two", rule("fd00::/8", "10.0.0.0/8") + "," + rule("10.0.0.0/8", "fd00::/8"), "rules at ingress[0], ingress[1] mix " + remedy},
	} {
		if code, out := in(t, s.createSecurityGroup, http.MethodPost, "r", "p", nil,
			`{"id":"`+tc.id+`","rules":{"ingress":[`+tc.rules+`],"egress":[]}}`); code != http.StatusCreated {
			t.Fatalf("create %s: %d %v", tc.id, code, out)
		}
		_, got := in(t, s.getSecurityGroup, http.MethodGet, "r", "p", map[string]string{"id": tc.id}, "")
		if reason, _ := got["statusReason"].(string); reason != tc.want {
			t.Errorf("%s: statusReason %q, want %q", tc.id, reason, tc.want)
		}
	}
	mixed := s.scopes[scope{"r", "p"}].groupsSec[at{id: "one"}]
	mixed.state = "failed"
	if got := securityGroupJSON(s.scopes[scope{"r", "p"}], mixed)["statusReason"]; got != "the fabric rejected the request" {
		t.Errorf("a failed group says %v", got)
	}
}

// TestAWalkthroughClusterHasNoHostedControlPlane checks that each hardware
// walkthrough cluster type returns an endpoint URL without a CA certificate or
// a hosted control plane.
func TestAWalkthroughClusterHasNoHostedControlPlane(t *testing.T) {
	s := newState()
	s.clusterAPI = &clusterAPI{caPEM: []byte("ca")}
	for _, ct := range []fakeClusterType{walkthroughPoolType(), walkthroughOneWorkerType(), walkthroughControlPlaneType()} {
		c := &cluster{id: ct.id, project: "p", ct: ct, version: ct.versions[0], state: "active"}
		control := s.clusterControlPlane("r", c)
		if control["hosted"] != nil {
			t.Errorf("%s answers a hosted control plane: %v", ct.id, control)
		}
		if endpoint := object(t, control["endpoint"]); endpoint["url"] == nil || endpoint["caCertificate"] != nil {
			t.Errorf("%s: endpoint %v, want the URL alone", ct.id, endpoint)
		}
	}
}

func TestACreatedTypeWithAControlPlanePoolHostsNone(t *testing.T) {
	s := newState()
	for id, pools := range map[string]string{
		"own":    `{"id":"control-plane","role":"control-plane","nodeCountDefault":1,"machineType":"m"},{"id":"w","role":"worker","nodeCountDefault":1,"machineType":"m"}`,
		"hosted": `{"id":"w","role":"worker","nodeCountDefault":1,"machineType":"m"}`,
	} {
		body := `{"id":"` + id + `","status":"available","displayName":"x","networkSchema":{"vpcs":[{"id":"fabric"}]},"k8s":{"k0sVersion":"v1.35.0+k0s.0"},"nodePools":[` + pools + `]}`
		if code, out := in(t, s.createClusterType, http.MethodPost, "r", "p", nil, body); code != http.StatusCreated {
			t.Fatalf("create type %s: %d %v", id, code, out)
		}
		ct, ok := s.findInCatalog(id)
		if !ok || ct.ownControlPlane != (id == "own") {
			t.Errorf("type %s brings its own control plane: %t", id, ct.ownControlPlane)
		}
	}
}
