package fake

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/google/uuid"
)

func clusterReservation(t *testing.T, body map[string]any, poolID string) string {
	t.Helper()
	for _, v := range listOf(t, body["nodePools"]) {
		pool := object(t, v)
		if pool["id"] != poolID {
			continue
		}
		raw, ok := pool["reservationId"]
		if !ok {
			return ""
		}
		id, ok := raw.(string)
		if !ok || uuid.Validate(id) != nil {
			t.Fatalf("invalid reservation %v", raw)
		}
		return id
	}
	t.Fatalf("missing pool %s", poolID)
	return ""
}

func reservationMembers(t *testing.T, s *state, id, pool string, want int) {
	t.Helper()
	seen := make(map[string]bool)
	token := ""
	for pages := 0; ; pages++ {
		if pages > want {
			t.Fatal("reservation list did not end")
		}
		r := httptest.NewRequest(http.MethodGet, "/?reservationUuid="+id+"&pageSize=1&pageToken="+url.QueryEscape(token), nil)
		r.SetPathValue("region", "r")
		r.SetPathValue("project", "p")
		w := httptest.NewRecorder()
		s.listInstances(w, r)
		var response struct {
			Instances     []struct{ ID, ReservationUUID, NodePool, ClusterID string }
			NextPageToken string
		}
		if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || w.Code != http.StatusOK {
			t.Fatalf("reservation list returned HTTP %d, decode error %v", w.Code, err)
		}
		for _, member := range response.Instances {
			if member.ID == "" || seen[member.ID] || member.ReservationUUID != id || member.NodePool != pool || member.ClusterID != "c" {
				t.Fatalf("unexpected member of reservation %s: %+v", id, member)
			}
			seen[member.ID] = true
			code, got := call(t, s.getInstance, http.MethodGet, member.ID, "")
			if code != http.StatusOK || got["id"] != member.ID || got["reservationUuid"] != id || got["nodePool"] != pool || got["clusterId"] != "c" {
				t.Fatalf("instance %s disagrees with reservation list: HTTP %d, %v", member.ID, code, got)
			}
		}
		token = response.NextPageToken
		if token == "" {
			break
		}
	}
	if len(seen) != want {
		t.Fatalf("reservation returned %d unique instances, want %d", len(seen), want)
	}
}

func TestClusterReservationHistory(t *testing.T) {
	t.Parallel()
	s := newState()
	if err := reserveClusterTypes(s.catalog, "gpu-training"); err != nil {
		t.Fatal(err)
	}
	const worker = "gpu-workers"
	const body = `{"id":"c","clusterType":"/v1/regions/r/compute/cluster-types/gpu-training","nodePools":[{"id":"gpu-workers","nodeCount":0}]}`
	code, out := call(t, s.createCluster, http.MethodPost, "", body)
	if code != http.StatusCreated {
		t.Fatal(code, out)
	}
	if clusterReservation(t, out, controlPlane) != "" {
		t.Fatal("create returned an unconfirmed reservation")
	}
	empty := settleNow(t, s)
	cp := clusterReservation(t, empty, controlPlane)
	if cp == "" || clusterReservation(t, empty, worker) != "" {
		t.Fatal("only the control plane should have a reservation")
	}
	reservationMembers(t, s, cp, controlPlane, 1)
	var held string
	for _, size := range []int{2, 0, 1} {
		request := fmt.Sprintf(`{"nodePools":[{"id":"gpu-workers","nodeCount":%d}]}`, size)
		status, answer := call(t, s.scaleCluster, http.MethodPost, "c", request)
		if status != http.StatusOK {
			t.Fatal(status, answer)
		}
		settled := settleNow(t, s)
		current := clusterReservation(t, settled, worker)
		if current == "" || current == cp || clusterReservation(t, settled, controlPlane) != cp {
			t.Fatalf("wrong reservation after scaling to %d", size)
		}
		if size == 0 && current != held {
			t.Fatal("released pool lost its last reservation")
		}
		held = current
		if clusterReservation(t, settleNow(t, s), worker) != current {
			t.Fatal("a read changed the reservation")
		}
		reservationMembers(t, s, current, worker, size)
	}
}

func TestClusterReservationAbsent(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ types, name, state string }{
		{"", "plain", "active"}, {"gpu-inference", "different", "active"}, {"gpu-training", createFails, "failed"},
	} {
		s := newState()
		if err := reserveClusterTypes(s.catalog, tc.types); err != nil {
			t.Fatal(err)
		}
		body := fmt.Sprintf(`{"id":"c","displayName":%q,"clusterType":"/v1/regions/r/compute/cluster-types/gpu-training"}`, tc.name)
		if code, out := call(t, s.createCluster, http.MethodPost, "", body); code != http.StatusCreated {
			t.Fatal(code, out)
		}
		got := settleNow(t, s)
		if got["state"] != tc.state || clusterReservation(t, got, "gpu-workers") != "" || clusterReservation(t, got, controlPlane) != "" {
			t.Fatalf("unexpected state or reservation for %s", tc.name)
		}
	}
	if reserveClusterTypes(newState().catalog, "unknown") == nil {
		t.Fatal("accepted an unknown cluster type")
	}
}

func TestWalkthroughReservations(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		kind, pool string
		count      int
	}{
		{"cpu-general", "workers", 1},
		{"gpu-chain", "workers", 2},
		{"gpu-training", controlPlane, 0},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			s := newState()
			if err := reserveClusterTypes(s.catalog, "cpu-general,gpu-chain"); err != nil {
				t.Fatal(err)
			}
			body := fmt.Sprintf(`{"id":"c","clusterType":"/v1/regions/r/compute/cluster-types/%s"}`, tc.kind)
			code, out := call(t, s.createCluster, http.MethodPost, "", body)
			if code != http.StatusCreated || clusterReservation(t, out, tc.pool) != "" {
				t.Fatal(code, out)
			}
			settled := settleNow(t, s)
			if settled["state"] != "active" {
				t.Fatal(settled)
			}
			id := clusterReservation(t, settled, tc.pool)
			if (id == "") != (tc.count == 0) {
				t.Fatalf("unexpected reservation %q for %s", id, tc.kind)
			}
			if id != "" {
				reservationMembers(t, s, id, tc.pool, tc.count)
			}
		})
	}
}

func TestClusterScaleDownKeepsHealthyOlderMachines(t *testing.T) {
	s := newState()
	createAt(t, s, inferenceV1, 5)
	o := s.scopes[scope{"r", "p"}]
	c := o.clusters[at{"", "c"}]
	var workers []fakeInstance
	for _, in := range c.instances(o) {
		if in.pool == "workers" {
			workers = append(workers, in)
		}
	}
	// A marked healthy machine precedes an unmarked powered-off machine.
	// Of the two marks, the earlier name is removed first.
	a, b := workers[0].id, workers[1].id
	if a > b {
		a, b = b, a
	}
	c.markedMachines = map[string]bool{a: true, b: true}
	o.power[workers[2].id] = powered{action: "powerOff"}
	for _, step := range []struct {
		target  int
		removed string
	}{{4, a}, {3, b}, {2, workers[2].id}, {1, workers[4].id}} {
		body := fmt.Sprintf(`{"nodePools":[{"id":"workers","nodeCount":%d}]}`, step.target)
		if code, out := call(t, s.scaleCluster, http.MethodPost, "c", body); code != http.StatusOK {
			t.Fatalf("scale: %d %v", code, out)
		}
		settleNow(t, s)
		checkScaleDownVictim(t, c.instances(o), step.target, step.removed)
	}
}

func checkScaleDownVictim(t *testing.T, instances []fakeInstance, target int, removed string) {
	t.Helper()
	count := 0
	for _, in := range instances {
		if in.id == removed {
			t.Fatalf("scale to %d kept %s", target, removed)
		}
		if in.pool == "workers" {
			count++
		}
	}
	if count != target {
		t.Fatalf("scale to %d kept %d workers", target, count)
	}
}

func TestClusterRegrowthUsesFreshInstanceIDs(t *testing.T) {
	s := newState()
	body := `{"id":"c","clusterType":"/v1/regions/r/compute/cluster-types/gpu-training","nodePools":[{"id":"gpu-workers","nodeCount":3}]}`
	if code, out := call(t, s.createCluster, http.MethodPost, "", body); code != http.StatusCreated {
		t.Fatalf("create: HTTP %d, %v", code, out)
	}
	settleNow(t, s)
	seen := listedRegrowthWorkerIDs(t, s)
	for _, size := range []int{2, 1, 3, 0, 2} {
		before := listedRegrowthWorkerIDs(t, s)
		body := fmt.Sprintf(`{"nodePools":[{"id":"gpu-workers","nodeCount":%d}]}`, size)
		if code, out := call(t, s.scaleCluster, http.MethodPost, "c", body); code != http.StatusOK {
			t.Fatalf("scale to %d: HTTP %d, %v", size, code, out)
		}
		settleNow(t, s)
		after := listedRegrowthWorkerIDs(t, s)
		if len(after) != size {
			t.Fatalf("scale to %d yielded %v", size, after)
		}
		for id := range after {
			if seen[id] && !before[id] {
				t.Fatalf("scale to %d reused removed instance %s", size, id)
			}
			seen[id] = true
		}
	}
}

func listedRegrowthWorkerIDs(t *testing.T, s *state) map[string]bool {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/?clusterId=c&nodePool=gpu-workers&limit=10", nil)
	req.SetPathValue("region", "r")
	req.SetPathValue("project", "p")
	w := httptest.NewRecorder()
	s.listInstances(w, req)
	var response struct {
		Instances []struct{ ID string }
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || w.Code != http.StatusOK {
		t.Fatalf("list workers: HTTP %d, decode error %v", w.Code, err)
	}
	out := make(map[string]bool)
	for _, instance := range response.Instances {
		out[instance.ID] = true
	}
	return out
}
