package fake

import (
	"maps"
	"net/http"
	"reflect"
	"testing"
	"time"
)

func TestUpgradeKeepsPoolTopology(t *testing.T) {
	const prefix = "/v1/regions/r/compute/cluster-types/gpu-poolgrow/versions/eeeeeeee-0000-4000-8000-00000000000"
	s := newState()
	createOf(t, s, "gpu-poolgrow", "eeeeeeee-0000-4000-8000-000000000001", 2)
	before := settleNow(t, s)
	if code, out := upgrade(t, s, "eeeeeeee-0000-4000-8000-000000000002"); code != http.StatusOK {
		t.Fatalf("upgrade returned %d %v, want 200", code, out)
	}
	after := settleNow(t, s)
	if after["state"] != "active" || after["clusterType"] != prefix+"2" {
		t.Fatalf("cluster did not settle on the target: %v", after)
	}
	oldPools, newPools := listOf(t, before["nodePools"]), listOf(t, after["nodePools"])
	if len(oldPools) != len(newPools) {
		t.Fatalf("upgrade changed the number of node pools from %d to %d", len(oldPools), len(newPools))
	}
	for i, oldPool := range oldPools {
		oldTopology := upgradePoolTopology(t, object(t, oldPool))
		newTopology := upgradePoolTopology(t, object(t, newPools[i]))
		if !reflect.DeepEqual(oldTopology, newTopology) {
			t.Errorf("upgrade changed node pool from %v to %v", oldTopology, newTopology)
		}
	}
}

func upgradePoolTopology(t *testing.T, pool map[string]any) map[string]any {
	t.Helper()
	// The timestamp and read-only display name follow the bound version.
	updatedAt, _ := pool["updatedAt"].(string)
	if _, err := time.Parse(time.RFC3339, updatedAt); err != nil {
		t.Errorf("pool %v has invalid updatedAt %v: %v", pool["id"], pool["updatedAt"], err)
	}
	if displayName, present := pool["displayName"]; present {
		if _, ok := displayName.(string); !ok {
			t.Errorf("pool %v has invalid displayName %v", pool["id"], displayName)
		}
	}
	topology := maps.Clone(pool)
	delete(topology, "updatedAt")
	delete(topology, "displayName")
	return topology
}
