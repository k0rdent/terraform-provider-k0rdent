package fake

import (
	"net/http"
	"testing"
)

// A pool whose current taints carry a reserved key takes a change only
// when it replaces those taints too.
func TestLegacyReservedTaintNeedsItsTaintsReplaced(t *testing.T) {
	s := newState()
	body := `{"id":"c","clusterType":"/v1/regions/r/compute/cluster-types/mixed-cpu-gpu","displayName":"` + legacyReservedTaint + `"}`
	if code, out := call(t, s.createCluster, http.MethodPost, "", body); code != http.StatusCreated {
		t.Fatalf("create returned %d %v", code, out)
	}
	taints, _ := poolBody(t, settleNow(t, s), "cpu-workers")["taints"].([]any)
	if len(taints) != 1 || object(t, taints[0])["key"] != "node.kubernetes.io/not-ready" {
		t.Fatalf("cpu-workers reads taints %v, want the reserved one", taints)
	}
	code, out := call(t, s.updateCluster, http.MethodPatch, "c", `{"nodePools":[{"id":"cpu-workers","labels":{"role":"batch"}}]}`)
	refusal(t, code, out, http.StatusUnprocessableEntity, "leaves out taints")
	code, out = call(t, s.updateCluster, http.MethodPatch, "c", `{"nodePools":[{"id":"cpu-workers","labels":{"role":"batch"},"taints":[]}]}`)
	if code != http.StatusAccepted {
		t.Fatalf("a change that replaces the taints returned %d %v, want 202", code, out)
	}
}

// The same holds for labels: a pool whose current labels carry a reserved
// key takes a taints change only when it replaces those labels too.
func TestLegacyReservedLabelNeedsItsLabelsReplaced(t *testing.T) {
	s := newState()
	createAt(t, s, inferenceV1, 2)
	c := s.scopes[scope{"r", "p"}].clusters[at{id: "c"}]
	c.poolMetadata["workers"] = fakePoolMetadata{labels: map[string]string{"ufo.mirantis.com/networkbundle": "legacy"}}
	code, out := call(t, s.updateCluster, http.MethodPatch, "c", `{"nodePools":[{"id":"workers","taints":[]}]}`)
	refusal(t, code, out, http.StatusUnprocessableEntity, "leaves out labels")
	code, out = call(t, s.updateCluster, http.MethodPatch, "c", `{"nodePools":[{"id":"workers","labels":{},"taints":[{"key":"dedicated","effect":"NoSchedule"}]}]}`)
	if code != http.StatusAccepted {
		t.Fatalf("a change that replaces the labels returned %d %v, want 202", code, out)
	}
}
