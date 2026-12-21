package fake

import (
	"net/http"
	"strings"
	"testing"
)

func TestCreateClusterRefusesInheritedMachineReservedKeys(t *testing.T) {
	for _, tc := range []struct {
		key      string
		metadata fakePoolMetadata
	}{
		{"ufo.mirantis.com/networkbundle", fakePoolMetadata{labels: map[string]string{"ufo.mirantis.com/networkbundle": "legacy"}}},
		{"node.kubernetes.io/not-ready", fakePoolMetadata{taints: []fakeTaint{{Key: "node.kubernetes.io/not-ready", Effect: "NoExecute"}}}},
	} {
		t.Run(tc.key, func(t *testing.T) {
			s := newState()
			_, index, _ := s.findCatalogEntry("gpu-inference")
			s.catalog[index].versions[1].poolMetadata = map[string]fakePoolMetadata{"workers": tc.metadata}
			body := `{"id":"c","clusterType":"` + inferenceRef + "/versions/" + inferenceV2 + `"}`
			status, response := call(t, s.createCluster, http.MethodPost, "", body)
			if status != http.StatusUnprocessableEntity || !strings.Contains(object(t, response["error"])["message"].(string), tc.key) {
				t.Fatalf("create returned %d %v, want a refusal naming %s", status, response, tc.key)
			}
		})
	}
}

func TestStandaloneControlPlaneReplacementBlocksUpgradeUntilRegrowth(t *testing.T) {
	s := newState()
	_, index, _ := s.findCatalogEntry("gpu-inference")
	s.catalog[index].pools[0].def = i32(3)
	s.catalog[index].pools[0].min = i32(3)
	s.catalog[index].pools[0].max = i32(5)
	body := `{"id":"c","displayName":"` + standaloneControlPlane + `","clusterType":"` + inferenceRef + "/versions/" + inferenceV2 + `"}`
	if code, out := call(t, s.createCluster, http.MethodPost, "", body); code != http.StatusCreated {
		t.Fatalf("create returned %d %v", code, out)
	}
	settleNow(t, s)

	o := s.scopes[scope{"r", "p"}]
	c := o.clusters[at{id: "c"}]
	for _, machine := range c.instances(o) {
		if machine.pool == controlPlane {
			c.markedMachines = map[string]bool{machine.id: true}
			break
		}
	}
	scale := func(target, expected string) {
		t.Helper()
		body := `{"nodePools":[{"id":"control-plane","nodeCount":` + target + `}]}`
		if code, out := call(t, s.scaleCluster, http.MethodPost, "c", body); code != http.StatusOK {
			t.Fatalf("scale to %s returned %d %v", target, code, out)
		}
		plane := object(t, settleNow(t, s)["controlPlane"])
		if (plane["replacementIncomplete"] == true) != (expected == "incomplete") {
			t.Fatalf("scale to %s returned %v, want replacement %s", target, plane, expected)
		}
	}
	scale("2", "incomplete")
	if code, out := upgrade(t, s, inferenceV4); code != http.StatusConflict {
		t.Fatalf("upgrade with an incomplete replacement returned %d %v", code, out)
	}
	scale("3", "complete")
	if code, out := upgrade(t, s, inferenceV4); code != http.StatusOK {
		t.Fatalf("upgrade after replacement returned %d %v", code, out)
	}
}

func TestStandaloneControlPlaneGrowthRefusesWorkerTimeoutMarkers(t *testing.T) {
	for _, marker := range []string{scaleNoneJoined, scaleNotReady, scalePartialTimeout, scalePartialCancel, scaleRefusedUnchanged} {
		t.Run(marker, func(t *testing.T) {
			s := newState()
			_, index, _ := s.findCatalogEntry("gpu-inference")
			s.catalog[index].pools[0].def = i32(3)
			s.catalog[index].pools[0].max = i32(5)
			body := `{"id":"c","displayName":"` + standaloneControlPlane + " " + marker + `","clusterType":"` + inferenceRef + "/versions/" + inferenceV2 + `"}`
			if code, out := call(t, s.createCluster, http.MethodPost, "", body); code != http.StatusCreated {
				t.Fatalf("create returned %d %v", code, out)
			}
			settleNow(t, s)
			if code, out := call(t, s.scaleCluster, http.MethodPost, "c", `{"nodePools":[{"id":"control-plane","nodeCount":5}]}`); code != http.StatusUnprocessableEntity {
				t.Fatalf("scale returned %d %v, want 422", code, out)
			}
			c := s.scopes[scope{"r", "p"}].clusters[at{id: "c"}]
			if c.state != "active" || c.pools[controlPlane] != 3 || len(c.targets) != 0 {
				t.Fatalf("refused growth changed the cluster: state=%s, pools=%v, targets=%v", c.state, c.pools, c.targets)
			}
		})
	}
}
