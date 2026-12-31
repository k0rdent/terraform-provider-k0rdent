package realapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"
	"testing"
)

func TestHardwareStorageProofChecksTheFileStoreRead(t *testing.T) {
	for _, tc := range []struct {
		name             string
		readCapacity     float64
		platformCapacity int64
		missingShareType bool
		want             verdict
		diagnostic       string
	}{
		{"matching", 10, 10, false, right, ""},
		{"wrong capacity from the data source", 9, 10, false, wrong, "data.k0rdent_file_store.this[0].capacity_gib"},
		{"wrong capacity from the API", 10, 9, false, wrong, "k0rdent_file_store.this[0].capacity_gib on platform"},
		{"missing share type", 10, 10, true, pending, "data.k0rdent_share_type.chosen[0].id"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan, resources, outputs := fullRestSnapshot(t)
			build := maps.Clone(restBuild)
			build["file_store"] = true
			store := maps.Clone(lateStoreIs)
			store["share_type"] = "demo"
			resources[resourceName(storeAddress)] = store
			read := maps.Clone(store)
			read["capacity_gib"] = tc.readCapacity
			resources["data."+resourceName(storeAddress)] = read
			if !tc.missingShareType {
				resources["data."+resourceName("share_type.chosen[0]")] = attrs{"id": "demo"}
			}
			outputs["file_store"] = attrs{"id": "s", "state": "active", "capacity": "10 GiB of demo", "mount": "10.0.0.9:/a", "grants": attrs{"g": "active"}}
			outputs["scorecard"]["file store"] = "made s, active, settled"
			rows := []any{}
			for address, values := range resources {
				rows = append(rows, attrs{"address": address, "values": values})
			}
			plan["prior_state"] = attrs{"values": attrs{"root_module": attrs{"resources": rows}}}
			object(plan["variables"])["file_store"] = attrs{"value": attrs{"capacity_gib": 10}}
			object(plan["output_changes"])["file_store"] = attrs{"actions": []string{"no-op"}, "after": outputs["file_store"]}
			saved, err := readSavedPlan([]byte(restJSON(t, plan)))
			if err != nil {
				t.Fatal(err)
			}
			land := lateLandscape()
			readStore := land.store
			land.store = func(ctx context.Context, id string) (lateStore, error) {
				store, err := readStore(ctx, id)
				// Decode the same response fields as the platform read.
				err = errors.Join(err, json.Unmarshal(fmt.Appendf(nil, `{"capacityGiB":%d,"shareType":"demo"}`, tc.platformCapacity), &store))
				return store, err
			}
			w := walkthroughRun{hw: &hwRun{land: land}, build: build}
			got, why, _ := w.checkFinal(context.Background(), saved)
			t.Logf("final storage verdict %v, %v", got, why)
			if got != tc.want || !strings.Contains(strings.Join(why, " "), tc.diagnostic) {
				t.Fatalf("storage verdict = %v, want %v. %v", got, tc.want, why)
			}
		})
	}
}
