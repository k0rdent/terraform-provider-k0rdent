package fake

import (
	"net/http"
	"reflect"
	"strings"
	"testing"
)

const trainingRef = "/v1/regions/r/compute/cluster-types/gpu-training"

func createTraining(t *testing.T, s *state, displayName, pools string) map[string]any {
	t.Helper()
	body := `{"id":"c","clusterType":"` + trainingRef + `","displayName":"` + displayName + `","nodePools":` + pools + `}`
	code, out := call(t, s.createCluster, http.MethodPost, "", body)
	if code != http.StatusCreated {
		t.Fatalf("create returned %d %v", code, out)
	}
	return settleNow(t, s)
}

func poolBody(t *testing.T, cluster map[string]any, id string) map[string]any {
	t.Helper()
	pools, _ := cluster["nodePools"].([]any)
	for _, p := range pools {
		if pool := object(t, p); pool["id"] == id {
			return pool
		}
	}
	t.Fatalf("no pool %q in %v", id, cluster)
	return nil
}

func refusal(t *testing.T, code int, out map[string]any, status int, want string) {
	t.Helper()
	msg, _ := object(t, out["error"])["message"].(string)
	if code != status || !strings.Contains(msg, want) {
		t.Fatalf("got %d %v, want %d naming %q", code, out, status, want)
	}
}

func TestCreateClusterReplacesPoolMetadataPerField(t *testing.T) {
	for _, tc := range []struct {
		name, pool         string
		labels, taints     any
		wantLabels, absent string
	}{
		{name: "sent", pool: `{"id":"gpu-workers","labels":{"role":"gpu"},"taints":[{"key":"dedicated","value":"gpu","effect":"NoSchedule"}]}`,
			labels: map[string]any{"role": "gpu"}, taints: []any{map[string]any{"key": "dedicated", "value": "gpu", "effect": "NoSchedule"}}},
		{name: "labels only", pool: `{"id":"gpu-workers","labels":{"role":"gpu"}}`,
			labels: map[string]any{"role": "gpu"}, taints: []any{
				map[string]any{"key": "accelerator", "effect": "NoExecute"},
				map[string]any{"key": "gpu", "value": "reserved", "effect": "NoSchedule"},
			}},
		{name: "cleared", pool: `{"id":"gpu-workers","labels":{},"taints":[]}`},
		{name: "omitted", pool: `{"id":"gpu-workers"}`,
			labels: map[string]any{"accelerator": "gpu", "node.kubernetes.io/gpu": "true"}, taints: []any{
				map[string]any{"key": "accelerator", "effect": "NoExecute"},
				map[string]any{"key": "gpu", "value": "reserved", "effect": "NoSchedule"},
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := poolBody(t, createTraining(t, newState(), "c", "["+tc.pool+"]"), "gpu-workers")
			if !reflect.DeepEqual(pool["labels"], tc.labels) || !reflect.DeepEqual(pool["taints"], tc.taints) {
				t.Fatalf("pool reads labels %v and taints %v, want %v and %v", pool["labels"], pool["taints"], tc.labels, tc.taints)
			}
		})
	}
}

func TestCreateClusterRefusesPoolMetadataTheContractRefuses(t *testing.T) {
	for _, tc := range []struct{ name, pool, want string }{
		{"null labels", `{"id":"gpu-workers","labels":null}`, "null is refused"},
		{"null taints", `{"id":"gpu-workers","taints":null}`, "null is refused"},
		{"control plane", `{"id":"control-plane","labels":{"role":"system"}}`, "only valid on a worker pool"},
		{"reserved label", `{"id":"gpu-workers","labels":{"cluster.x-k8s.io/owned":"x"}}`, "reserved on the pool's machines"},
		{"reserved taint", `{"id":"gpu-workers","taints":[{"key":"node.kubernetes.io/not-ready","effect":"NoExecute"}]}`, "reserved for Kubernetes"},
		{"repeated taint", `{"id":"gpu-workers","taints":[{"key":"a","effect":"NoSchedule"},{"key":"a","value":"b","effect":"NoSchedule"}]}`, "may appear only once"},
		{"unknown field", `{"id":"gpu-workers","taints":[{"key":"a","effect":"NoSchedule","extra":1}]}`, "unknown field"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"id":"c","clusterType":"` + trainingRef + `","nodePools":[` + tc.pool + `]}`
			code, out := call(t, newState().createCluster, http.MethodPost, "", body)
			refusal(t, code, out, http.StatusUnprocessableEntity, tc.want)
		})
	}
	// An empty set on a control-plane pool asks for none, which is what it has.
	createTraining(t, newState(), "c", `[{"id":"control-plane","labels":{},"taints":[]}]`)
}

func TestUpdateClusterChangesPoolMetadataInOneOperation(t *testing.T) {
	s := newState()
	createTraining(t, s, "c", `[{"id":"gpu-workers","labels":{"role":"gpu"}}]`)
	code, out := call(t, s.updateCluster, http.MethodPatch, "c", `{"nodePools":[{"id":"gpu-workers","labels":{"role":"batch"},"taints":[]}]}`)
	if code != http.StatusAccepted || out["state"] != "updating" {
		t.Fatalf("update returned %d %v, want 202 updating", code, out)
	}
	pending := poolBody(t, out, "gpu-workers")
	if !reflect.DeepEqual(pending["targetLabels"], map[string]any{"role": "batch"}) || !reflect.DeepEqual(pending["targetTaints"], []any{}) ||
		!reflect.DeepEqual(pending["labels"], map[string]any{"role": "gpu"}) {
		t.Fatalf("the pending pool reads %v, want the old labels and the targets", pending)
	}
	pool := poolBody(t, settleNow(t, s), "gpu-workers")
	if !reflect.DeepEqual(pool["labels"], map[string]any{"role": "batch"}) || pool["taints"] != nil || pool["targetLabels"] != nil {
		t.Fatalf("the settled pool reads %v, want role=batch and no taints", pool)
	}

	// A field left out of the entry keeps the pool's set.
	if code, out := call(t, s.updateCluster, http.MethodPatch, "c", `{"nodePools":[{"id":"gpu-workers","taints":[{"key":"dedicated","effect":"NoSchedule"}]}]}`); code != http.StatusAccepted {
		t.Fatalf("taints update returned %d %v", code, out)
	}
	pool = poolBody(t, settleNow(t, s), "gpu-workers")
	if !reflect.DeepEqual(pool["labels"], map[string]any{"role": "batch"}) || len(pool["taints"].([]any)) != 1 {
		t.Fatalf("after a taints-only update the pool reads %v", pool)
	}

	// An entry equal to the pool's set changes nothing and starts nothing.
	code, out = call(t, s.updateCluster, http.MethodPatch, "c", `{"nodePools":[{"id":"gpu-workers","labels":{"role":"batch"}}]}`)
	if code != http.StatusOK || out["state"] != "active" {
		t.Fatalf("an unchanged entry returned %d %v, want 200 active", code, out)
	}
}

func TestUpdateClusterRefusesPoolMetadataTheContractRefuses(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
		want       string
	}{
		{"combined", `{"displayName":"x","nodePools":[{"id":"gpu-workers","labels":{}}]}`, http.StatusUnprocessableEntity, "send it on its own"},
		{"empty list", `{"nodePools":[]}`, http.StatusUnprocessableEntity, "at least one pool"},
		{"unknown pool", `{"nodePools":[{"id":"nope","labels":{}}]}`, http.StatusUnprocessableEntity, "names no node pool"},
		{"repeated pool", `{"nodePools":[{"id":"gpu-workers","labels":{}},{"id":"gpu-workers","taints":[]}]}`, http.StatusUnprocessableEntity, "is repeated"},
		{"node count", `{"nodePools":[{"id":"gpu-workers","nodeCount":3,"labels":{}}]}`, http.StatusUnprocessableEntity, "scaleCluster"},
		{"neither field", `{"nodePools":[{"id":"gpu-workers"}]}`, http.StatusUnprocessableEntity, "neither labels nor taints"},
		{"null", `{"nodePools":[{"id":"gpu-workers","labels":null}]}`, http.StatusUnprocessableEntity, "null is refused"},
		{"control plane", `{"nodePools":[{"id":"control-plane","taints":[{"key":"a","effect":"NoSchedule"}]}]}`, http.StatusUnprocessableEntity, "only valid on a worker pool"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newState()
			createTraining(t, s, "c", `[]`)
			code, out := call(t, s.updateCluster, http.MethodPatch, "c", tc.body)
			refusal(t, code, out, tc.status, tc.want)
		})
	}
	s := newState()
	createTraining(t, s, "c", `[]`)
	if code, out := call(t, s.scaleCluster, http.MethodPost, "c", `{"nodePools":[{"id":"gpu-workers","nodeCount":3}]}`); code != http.StatusOK {
		t.Fatalf("scale returned %d %v", code, out)
	}
	code, out := call(t, s.updateCluster, http.MethodPatch, "c", `{"nodePools":[{"id":"gpu-workers","labels":{}}]}`)
	refusal(t, code, out, http.StatusConflict, "needs it active")
}

func TestUpdateClusterPoolMetadataFailureKeepsTheSets(t *testing.T) {
	s := newState()
	before := poolBody(t, createTraining(t, s, poolMetadataFails, `[]`), "gpu-workers")
	if code, out := call(t, s.updateCluster, http.MethodPatch, "c", `{"nodePools":[{"id":"gpu-workers","labels":{"role":"gpu"}}]}`); code != http.StatusAccepted {
		t.Fatalf("update returned %d %v", code, out)
	}
	settled := settleNow(t, s)
	after := poolBody(t, settled, "gpu-workers")
	op := object(t, settled["operation"])
	if settled["state"] != "active" || op["status"] != "failed" || !reflect.DeepEqual(before["labels"], after["labels"]) {
		t.Fatalf("the failed change settled %v with operation %v and labels %v, want active, failed and %v",
			settled["state"], op, after["labels"], before["labels"])
	}
}

func TestCancelledPoolMetadataChangeKeepsTheSets(t *testing.T) {
	s := newState()
	before := poolBody(t, createTraining(t, s, "c", `[]`), "gpu-workers")
	code, out := call(t, s.updateCluster, http.MethodPatch, "c", `{"nodePools":[{"id":"gpu-workers","taints":[]}]}`)
	if code != http.StatusAccepted {
		t.Fatalf("update returned %d %v", code, out)
	}
	op := object(t, out["operation"])
	if code, out := call(t, s.cancelCluster, http.MethodPost, "c", `{"executionId":"`+op["executionId"].(string)+`"}`); code != http.StatusAccepted {
		t.Fatalf("cancel returned %d %v", code, out)
	}
	settled := settleNow(t, s)
	after := poolBody(t, settled, "gpu-workers")
	if settled["state"] != "active" || object(t, settled["operation"])["status"] != "cancelled" || !reflect.DeepEqual(before["taints"], after["taints"]) {
		t.Fatalf("the cancelled change settled %v with taints %v, want active and %v", settled["state"], after["taints"], before["taints"])
	}
}
