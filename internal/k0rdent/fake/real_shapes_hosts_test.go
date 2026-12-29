package fake

import (
	"net/http"
	"testing"
)

// Hardware runs in November 2026, on API v1.3.0 and v1.3.1-dev.1, recorded
// these shapes. The v1.3.2 contract still has every field.

// A pool names its reservation from the first progress report on. The phase and
// the fired hosts are there only while the operation runs.
func TestAnInstanceGroupPoolReportsItsReservation(t *testing.T) {
	s := newState()
	body := `{"id":"x","clusterType":"` + inferenceRef + `/versions/` + inferenceV2 + `","displayName":"` + createsSlowly + `","nodePools":[{"nodePool":"workers","size":2}]}`
	code, created := in(t, s.createInstanceGroup, http.MethodPost, "r", "p", nil, body)
	if code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, created)
	}
	if pool := poolsOf(t, created)["workers"]; pool["reservationId"] != nil || pool["reservationPhase"] != nil || pool["hostsFired"] != nil {
		t.Errorf("the create already answers a reservation: %v", pool)
	}
	var phases []any
	var id any
	for range slowReads + 5 {
		_, out := in(t, s.getInstanceGroup, http.MethodGet, "r", "p", map[string]string{"id": "x"}, "")
		pool := poolsOf(t, out)["workers"]
		if out["state"] != "creating" {
			if id == nil || pool["reservationId"] != id || pool["reservationPhase"] != nil || pool["hostsFired"] != nil {
				t.Errorf("settled pool %v, want reservation %v and nothing in flight", pool, id)
			}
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
	_, list := in(t, s.listInstances, http.MethodGet, "r", "p", nil, "")
	for _, row := range listOf(t, list["instances"]) {
		if host := object(t, row); host["nodePool"] == "workers" && host["reservationUuid"] != id {
			t.Errorf("a host of the group has reservation %v, want the pool's %v", host["reservationUuid"], id)
		}
	}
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
