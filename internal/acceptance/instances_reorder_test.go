package acceptance

import (
	"encoding/json"
	"net/http"
	"slices"
	"sync/atomic"
	"testing"
)

func TestAccInstances_ReorderedNetworkDataKeepsThePlanEmpty(t *testing.T) {
	t.Parallel()
	c := newCLIRun(t)
	const id = "inst-0000000000000000000000000000000b"
	const (
		original = iota
		reorderedInterfaces
		reorderedAddresses
		changedAddress
	)
	var response atomic.Int32
	collection := projectAPIPath("/compute/instances")
	proxyClusterRequests(t, c, nil, func(w http.ResponseWriter, req *http.Request) bool {
		ips := []string{"192.0.2.1", "192.0.2.2"}
		switch response.Load() {
		case reorderedAddresses:
			slices.Reverse(ips)
		case changedAddress:
			ips[1] = "192.0.2.3"
		}
		nics := []map[string]any{
			{"type": "ethernet", "macAddress": "00:00:5e:00:53:01", "ipAddresses": ips},
			{"type": "ethernet", "macAddress": "00:00:5e:00:53:02", "ipAddresses": []string{"198.51.100.1"}},
		}
		if response.Load() == reorderedInterfaces {
			slices.Reverse(nics)
		}
		host := map[string]any{"id": id, "networkConfiguration": nics}
		var body any
		switch req.URL.Path {
		case collection:
			body = map[string]any{"instances": []any{host}}
		case collection + "/" + id:
			body = host
		default:
			return false
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(body); err != nil {
			t.Error(err)
		}
		return true
	})
	c.write(`
data "k0rdent_instances" "all" {}
data "k0rdent_instance" "one" {
  id = data.k0rdent_instances.all.ids[0]
}
output "listed_interfaces" {
  value = data.k0rdent_instances.all.instances[0].network_interfaces
}
output "single_interfaces" {
  value = data.k0rdent_instance.one.network_interfaces
}
`)
	response.Store(original)
	c.step("save the original interface lists", 0, "192.0.2.2", "apply", "-auto-approve")
	for _, tc := range []struct {
		name string
		mode int32
		code int
		text string
	}{
		{"reordered_interfaces", reorderedInterfaces, 0, "No changes"},
		{"reordered_addresses", reorderedAddresses, 0, "No changes"},
		{"changed_address", changedAddress, 2, "192.0.2.3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response.Store(tc.mode)
			plan := *c
			plan.t = t
			plan.step(tc.name, tc.code, tc.text, "plan", "-detailed-exitcode")
		})
	}
}
