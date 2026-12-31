package fake

import (
	"net/http"
	"reflect"
	"testing"
)

// The contract refuses an upgrade whose target changes the cluster template
// while a pool's labels or taints carry a key reserved on its machines,
// naming the pool and the key. An upgrade that keeps the template isn't
// refused for such a key, and replacing the pool's set through `nodePools`
// first lets the template change through.
func TestUpgradeOverATemplateChangeRefusesAReservedKey(t *testing.T) {
	const reserved = "cluster.x-k8s.io/legacy"
	for _, tc := range []struct {
		name            string
		templateChanges bool
		replaceFirst    bool
		refused         bool
	}{
		{"template kept", false, false, false},
		{"template changed", true, false, true},
		{"template changed after the set is replaced", true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newState()
			_, index, _ := s.findCatalogEntry("gpu-inference")
			if tc.templateChanges {
				s.catalog[index].versions[1].clusterTemplateVersion = "v2"
			}
			createAt(t, s, inferenceV1, 2)
			c := s.scopes[scope{"r", "p"}].clusters[at{id: "c"}]
			c.poolMetadata["workers"] = fakePoolMetadata{labels: map[string]string{reserved: "x"}}
			if tc.replaceFirst {
				if code, out := call(t, s.updateCluster, http.MethodPatch, "c", `{"nodePools":[{"id":"workers","labels":{}}]}`); code != http.StatusAccepted {
					t.Fatalf("replacing the labels returned %d %v, want 202", code, out)
				}
				settleNow(t, s)
			}
			code, out := upgrade(t, s, inferenceV2)
			if tc.refused {
				refusal(t, code, out, http.StatusUnprocessableEntity, `node pool "workers" keeps key "`+reserved+`"`)
				return
			}
			if code != http.StatusOK {
				t.Fatalf("upgrade returned %d %v, want 200", code, out)
			}
		})
	}
}

// A simulated upgrade that adds a pool gives it the sets of the version it first
// appears at, and every pool the cluster already had keeps its own. On
// gpu-poolgrow-skip, version 2 is deprecated, so the `system` pool first
// appears at version 3 with `role = "v3"`.
func TestUpgradeGivesAnAddedPoolItsSetsAndKeepsTheOthers(t *testing.T) {
	const skip = "aeaeaeae-0000-4000-8000-00000000000"
	s := newState()
	createOf(t, s, "gpu-poolgrow-skip", skip+"1", 2)
	s.scopes[scope{"r", "p"}].clusters[at{id: "c"}].displayName = new("fake-upgrade-adds-pools")
	body := `{"nodePools":[{"id":"workers","labels":{"role":"kept"},"taints":[{"key":"dedicated","effect":"NoSchedule"}]}]}`
	if code, out := call(t, s.updateCluster, http.MethodPatch, "c", body); code != http.StatusAccepted {
		t.Fatalf("update returned %d %v, want 202", code, out)
	}
	settleNow(t, s)
	if code, out := upgrade(t, s, skip+"3"); code != http.StatusOK {
		t.Fatalf("upgrade returned %d %v, want 200", code, out)
	}
	settled := settleNow(t, s)
	if system := poolBody(t, settled, "system"); !reflect.DeepEqual(system["labels"], map[string]any{"role": "v3"}) || system["taints"] != nil {
		t.Errorf("the added pool reads %v, want the labels role=v3 of the version it first appears at and no taints", system)
	}
	workers := poolBody(t, settled, "workers")
	wantTaints := []any{map[string]any{"key": "dedicated", "effect": "NoSchedule"}}
	if !reflect.DeepEqual(workers["labels"], map[string]any{"role": "kept"}) || !reflect.DeepEqual(workers["taints"], wantTaints) {
		t.Errorf("the pool the cluster had reads %v after the upgrade, want its own labels role=kept and taint dedicated", workers)
	}
}
