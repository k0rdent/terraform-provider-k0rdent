package fake

import (
	"net/http"
	"reflect"
	"testing"
)

// The request schemas allow no null inside `nodePools`, so a null member is
// refused rather than read as an omission or an empty string.
func TestCreateClusterRefusesNullPoolFields(t *testing.T) {
	for _, tc := range []struct{ name, pools string }{
		{"null nodePools", `null`},
		{"null count", `[{"id":"gpu-workers","nodeCount":null}]`},
		{"null label value", `[{"id":"gpu-workers","labels":{"role":null}}]`},
		{"null taint value", `[{"id":"gpu-workers","taints":[{"key":"example","value":null,"effect":"NoSchedule"}]}]`},
		{"null taint", `[{"id":"gpu-workers","taints":[null]}]`},
		{"null pool entry", `[null]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"id":"c","clusterType":"` + trainingRef + `","nodePools":` + tc.pools + `}`
			code, out := call(t, newState().createCluster, http.MethodPost, "", body)
			refusal(t, code, out, http.StatusUnprocessableEntity, "null is refused")
		})
	}
}

func TestCreateClusterRefusesARepeatedPool(t *testing.T) {
	body := `{"id":"c","clusterType":"` + trainingRef + `","nodePools":[{"id":"gpu-workers","labels":{"first":"a"}},{"id":"gpu-workers","labels":{"last":"b"}}]}`
	code, out := call(t, newState().createCluster, http.MethodPost, "", body)
	refusal(t, code, out, http.StatusUnprocessableEntity, "is repeated")
	body = `{"id":"c","clusterType":"` + trainingRef + `","nodePools":[{"id":"gpu-workers","nodeCount":1},{"id":"gpu-workers","nodeCount":2}]}`
	code, out = call(t, newState().createCluster, http.MethodPost, "", body)
	refusal(t, code, out, http.StatusUnprocessableEntity, "is repeated")
}

func TestUpdateClusterRefusesNullPoolFields(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{"null nodePools", `{"nodePools":null}`},
		{"null sibling", `{"displayName":null,"nodePools":[{"id":"gpu-workers","labels":{}}]}`},
		{"null label value", `{"nodePools":[{"id":"gpu-workers","labels":{"role":null}}]}`},
		{"null taint value", `{"nodePools":[{"id":"gpu-workers","taints":[{"key":"example","value":null,"effect":"NoSchedule"}]}]}`},
		{"null taint", `{"nodePools":[{"id":"gpu-workers","taints":[null]}]}`},
		{"null pool entry", `{"nodePools":[null]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newState()
			before := poolBody(t, createTraining(t, s, "c", `[]`), "gpu-workers")
			code, out := call(t, s.updateCluster, http.MethodPatch, "c", tc.body)
			if code != http.StatusUnprocessableEntity {
				t.Fatalf("got %d %v, want 422", code, out)
			}
			if after := poolBody(t, settleNow(t, s), "gpu-workers"); !reflect.DeepEqual(before, after) {
				t.Fatalf("a refused PATCH changed the pool from %v to %v", before, after)
			}
		})
	}
}

// The contract ignores the deprecated `kubernetesVersion`, alongside
// `nodePools` too.
func TestUpdateClusterIgnoresTheDeprecatedKubernetesVersion(t *testing.T) {
	s := newState()
	createTraining(t, s, "c", `[]`)
	code, out := call(t, s.updateCluster, http.MethodPatch, "c", `{"kubernetesVersion":"v1.2.3","nodePools":[{"id":"gpu-workers","labels":{"role":"batch"}}]}`)
	if code != http.StatusAccepted {
		t.Fatalf("got %d %v, want 202", code, out)
	}
	if pool := poolBody(t, settleNow(t, s), "gpu-workers"); !reflect.DeepEqual(pool["labels"], map[string]any{"role": "batch"}) {
		t.Fatalf("the pool reads %v, want role=batch", pool["labels"])
	}
	if code, out := call(t, s.updateCluster, http.MethodPatch, "c", `{"kubernetesVersion":"v1.2.3"}`); code != http.StatusOK {
		t.Fatalf("got %d %v, want 200", code, out)
	}
}
