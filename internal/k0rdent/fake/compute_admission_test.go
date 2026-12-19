package fake

import (
	"fmt"
	"net/http"
	"testing"
)

// A ClusterType pool answers the default and the bounds it declares, a zero
// among them, and a pool that declares none has no key for them: the fake
// leaves an absent optional out and never answers it as null.
func TestAClusterTypePoolAnswersOnlyTheCountsItDeclares(t *testing.T) {
	ct := fakeClusterType{id: "t", pools: []fakePool{
		{id: "declared", def: i32(2), min: i32(0), max: i32(16)},
		{id: "bare", labels: map[string]string{}, taints: []fakeTaint{}},
	}}
	pools := listOf(t, clusterTypeJSON("r", ct, fakeVersion{version: 1})["nodePools"])
	if len(pools) != 2 {
		t.Fatalf("pools = %v, want two", pools)
	}
	declared, bare := object(t, pools[0]), object(t, pools[1])
	if declared["nodeCountDefault"] != int32(2) || declared["nodeCountMin"] != int32(0) || declared["nodeCountMax"] != int32(16) {
		t.Errorf("a pool declaring 2, 0 and 16 answers %v", declared)
	}
	for _, key := range []string{"nodeCountDefault", "nodeCountMin", "nodeCountMax", "labels", "taints"} {
		if _, ok := bare[key]; ok {
			t.Errorf("a pool that declares no %s answers one: %v", key, bare)
		}
	}
}

func createGPUTraining(t *testing.T, s *state) {
	t.Helper()
	body := `{"id":"c","clusterType":"/v1/regions/r/compute/cluster-types/gpu-training/versions/33333333-3333-3333-3333-333333333333",` +
		`"nodePools":[{"id":"gpu-workers","nodeCount":2}]}`
	if code, out := call(t, s.createCluster, http.MethodPost, "", body); code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, out)
	}
	settleNow(t, s)
}

func TestPoolLabelsAndTaintsReachTheTypeAndCluster(t *testing.T) {
	s := newState()
	ct := s.catalog[0]
	pools := listOf(t, clusterTypeJSON("r", ct, ct.versions[2])["nodePools"])
	worker := object(t, pools[1])
	labels := object(t, worker["labels"])
	if labels["accelerator"] != "gpu" || labels["node.kubernetes.io/gpu"] != "true" {
		t.Errorf("cluster type labels = %v", labels)
	}
	taints := listOf(t, worker["taints"])
	if len(taints) != 2 || object(t, taints[0])["key"] != "accelerator" ||
		object(t, taints[0])["effect"] != "NoExecute" || object(t, taints[0])["value"] != nil ||
		object(t, taints[1])["key"] != "gpu" || object(t, taints[1])["value"] != "reserved" ||
		object(t, taints[1])["effect"] != "NoSchedule" {
		t.Errorf("cluster type taints = %v", taints)
	}
	for _, key := range []string{"labels", "taints"} {
		if _, ok := object(t, pools[0])[key]; ok {
			t.Errorf("control plane answers %s, want it absent", key)
		}
	}

	createGPUTraining(t, s)
	out := settleNow(t, s)
	pool := object(t, listOf(t, out["nodePools"])[1])
	if object(t, pool["labels"])["accelerator"] != "gpu" || len(listOf(t, pool["taints"])) != 2 {
		t.Errorf("materialized pool = %v", pool)
	}
}

func TestEmptyPoolMetadata(t *testing.T) {
	type response struct {
		name     string
		wantCode int
		code     int
		out      map[string]any
	}
	s := newState()
	responses := []response{}
	code, out := call(t, s.getClusterType, http.MethodGet, "cpu-general", "")
	responses = append(responses, response{"type", http.StatusOK, code, out})
	versionPath := map[string]string{"id": "cpu-general", "versionId": "55555555-5555-5555-5555-555555555555"}
	code, out = in(t, s.getClusterTypeVersion, http.MethodGet, "r", "", versionPath, "")
	responses = append(responses, response{"version", http.StatusOK, code, out})
	request := `{"id":"c","clusterType":"/v1/regions/r/compute/cluster-types/cpu-general/versions/55555555-5555-5555-5555-555555555555"}`
	code, out = call(t, s.createCluster, http.MethodPost, "", request)
	responses = append(responses, response{"create", http.StatusCreated, code, out})
	code, out = call(t, s.getCluster, http.MethodGet, "c", "")
	responses = append(responses, response{"read", http.StatusOK, code, out})
	for _, response := range responses {
		if response.code != response.wantCode {
			t.Errorf("%s: code %d, want %d: %v", response.name, response.code, response.wantCode, response.out)
			continue
		}
		pools := listOf(t, response.out["nodePools"])
		if len(pools) != 1 {
			t.Errorf("%s: pools = %v, want one", response.name, pools)
			continue
		}
		for _, key := range []string{"labels", "taints"} {
			if _, ok := object(t, pools[0])[key]; ok {
				t.Errorf("%s: empty pool answers %s: %v", response.name, key, pools[0])
			}
		}
	}
}

func TestARefusedClusterScaleSettlesActiveUnchanged(t *testing.T) {
	s := newState()
	createGPUTraining(t, s)
	call(t, s.updateCluster, http.MethodPatch, "c", `{"displayName":"fake-scale-refused-unchanged"}`)
	if code, out := call(t, s.scaleCluster, http.MethodPost, "c", `{"nodePools":[{"id":"gpu-workers","nodeCount":3}]}`); code != http.StatusOK {
		t.Fatalf("scale: %d %v", code, out)
	}
	out := settleNow(t, s)
	op := object(t, out["operation"])
	if out["state"] != "active" || out["stateReason"] != "INSUFFICIENT_CAPACITY" ||
		out["stateMessage"] != "Scale-up failed, nothing changed: no GPU servers are available." ||
		op["status"] != "failed" || op["reason"] != out["stateReason"] || op["message"] != out["stateMessage"] {
		t.Fatalf("settled = %v", out)
	}
	pool := object(t, listOf(t, out["nodePools"])[1])
	if pool["nodeCount"] != float64(2) || pool["targetNodeCount"] != nil {
		t.Errorf("pool after the refused scale = %v", pool)
	}
}

func TestARefusedGroupScaleSettlesActiveWithWhatItHolds(t *testing.T) {
	s := newState()
	activeGroup(t, s, "fake-scale-refused-unchanged")
	if code, out := in(t, s.scaleInstanceGroup, http.MethodPost, "r", "p", map[string]string{"id": "x"},
		`{"nodePools":[{"nodePool":"workers","size":3}]}`); code != http.StatusOK {
		t.Fatalf("scale: %d %v", code, out)
	}
	var out map[string]any
	for range 10 {
		_, out = in(t, s.getInstanceGroup, http.MethodGet, "r", "p", map[string]string{"id": "x"}, "")
		if out["state"] == "active" {
			break
		}
	}
	if out["stateReason"] != "INSUFFICIENT_CAPACITY" ||
		out["stateMessage"] != "Scale-up failed, nothing changed: no GPU servers are available." {
		t.Fatalf("settled = %v", out)
	}
	pool := poolsOf(t, out)["workers"]
	if pool["desiredCount"] != float64(3) || pool["readyCount"] != float64(2) {
		t.Errorf("pool after the refused scale = %v", pool)
	}
}

// A get-by-id with includeStages=true names the stage in progress as
// `progress.current`, and has no such key once the operation has ended.
func TestAStagedReadNamesTheStageInProgressOnlyWhileOneRuns(t *testing.T) {
	s := newState()
	body := `{"id":"c","clusterType":"` + inferenceRef + `/versions/` + inferenceV2 + `"}`
	if code, out := call(t, s.createCluster, http.MethodPost, "", body); code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, out)
	}
	progress := object(t, object(t, readStages(t, s)["operation"])["progress"])
	if progress["current"] != "reserving-hardware" {
		t.Errorf("progress of a create in flight = %v, want current reserving-hardware", progress)
	}
	settleNow(t, s)
	progress = object(t, object(t, readStages(t, s)["operation"])["progress"])
	if current, ok := progress["current"]; ok {
		t.Errorf("progress of a settled create names current %v, want no key", current)
	}
}

func TestPartialScaleKeepsJoinedNodes(t *testing.T) {
	for _, tc := range []struct {
		marker, status, reason string
		stateReason            any
		kept                   int
	}{
		{"fake-scale-partial-timeout", "failed", "TIMEOUT", "TIMEOUT", 3},
		{"fake-scale-partial-cancel", "cancelled", "CANCELLED", nil, 3},
		{"fake-scale-none-joined", "failed", "TIMEOUT", "TIMEOUT", 2},
		{"fake-scale-not-ready", "failed", "TIMEOUT", "TIMEOUT", 4},
	} {
		t.Run(tc.marker, func(t *testing.T) {
			s := newState()
			createGPUTraining(t, s)
			call(t, s.updateCluster, http.MethodPatch, "c", `{"displayName":"`+tc.marker+`"}`)
			code, start := call(t, s.scaleCluster, http.MethodPost, "c", `{"nodePools":[{"id":"gpu-workers","nodeCount":4}]}`)
			if code != http.StatusOK || start["state"] != "updating" {
				t.Fatalf("scale: %d %v", code, start)
			}
			out := settleNow(t, s)
			op := object(t, out["operation"])
			pool := object(t, listOf(t, out["nodePools"])[1])
			if out["state"] != "active" || out["stateReason"] != tc.stateReason ||
				op["executionId"] != object(t, start["operation"])["executionId"] ||
				op["status"] != tc.status || op["reason"] != tc.reason ||
				op["message"] != fmt.Sprintf("%d of 4 requested worker nodes joined.", tc.kept) || out["stateMessage"] != op["message"] ||
				pool["nodeCount"] != float64(tc.kept) || pool["targetNodeCount"] != nil {
				t.Errorf("state = %v, stateReason = %v, operation = %v, pool = %v", out["state"], out["stateReason"], op, pool)
			}
		})
	}
}

func TestPartialGroupScaleKeepsTheDesiredAndHeldCountsSeparate(t *testing.T) {
	for _, tc := range []struct{ marker, reason string }{
		{"fake-scale-partial-timeout", "TIMEOUT"},
		{"fake-scale-partial-cancel", "CANCELLED"},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			s := newState()
			activeGroup(t, s, tc.marker)
			params := map[string]string{"id": "x"}
			if code, out := in(t, s.scaleInstanceGroup, http.MethodPost, "r", "p", params,
				`{"nodePools":[{"nodePool":"workers","size":4}]}`); code != http.StatusOK {
				t.Fatalf("scale: %d %v", code, out)
			}
			var out map[string]any
			for range 10 {
				_, out = in(t, s.getInstanceGroup, http.MethodGet, "r", "p", params, "")
				if out["state"] == "active" {
					break
				}
			}
			pool := poolsOf(t, out)["workers"]
			if out["state"] != "active" || out["stateReason"] != tc.reason ||
				pool["desiredCount"] != float64(4) || pool["readyCount"] != float64(3) || pool["notReadyCount"] != float64(0) {
				t.Errorf("reason = %v, settled pool = %v", out["stateReason"], pool)
			}
		})
	}
}
