package acceptance

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	standInID    = "capacity-fixture-b"
	standInToken = "stand-in-create-token"
)

var standInPath = clusterAPIPath(standInID)

func TestCapacityBlockerWaitsForAcceptedCancel(t *testing.T) {
	t.Parallel()
	busy := capacityOwned("creating", "busy-execution")
	cancelling := strings.Replace(busy, `"executionId":"busy-execution"`, `"executionId":"busy-execution","status":"cancelling"`, 1)
	b, _ := capacityStandIn(t,
		capacityGet(200, busy),
		capacityCancel(t, "busy-execution", http.StatusAccepted),
		capacityGet(200, cancelling),
		capacityGet(200, capacityOwned("failed", "busy-execution")),
		capacityDelete(http.StatusNoContent),
		capacityGet(http.StatusNotFound, ""),
	)
	b.uid, b.last, b.visible = "blocker-uid", "creating", true
	b.window = 5 * time.Second
	requireCapacityError(t, b.remove(), "")
}

type capacityStep struct {
	method, path string
	status       int
	body         string
	check        func(*http.Request)
}

type capacityClock struct{ now time.Time }

func (c *capacityClock) advance(d time.Duration) { c.now = c.now.Add(d) }

func capacityStandIn(t *testing.T, steps ...capacityStep) (*capacityBlocker, *capacityClock) {
	t.Helper()
	var mu sync.Mutex
	var next int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if next >= len(steps) {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		step := steps[next]
		next++
		serveCapacityStep(t, w, r, step)
	}))
	t.Cleanup(func() {
		server.Close()
		if next != len(steps) {
			t.Errorf("capacity stand-in saw %d of %d requests", next, len(steps))
		}
	})
	clock := &capacityClock{now: time.Unix(1_000, 0)}
	now := func() time.Time { return clock.now }
	b := &capacityBlocker{
		name: standInID, path: standInPath, token: standInToken, last: "not yet seen",
		window: 3 * time.Second, pause: time.Second, now: now, sleep: clock.advance,
		api: capacityAPI{endpoint: server.URL, client: server.Client(), token: standInBearer, now: now},
	}
	return b, clock
}

func serveCapacityStep(t *testing.T, w http.ResponseWriter, r *http.Request, s capacityStep) {
	t.Helper()
	if r.Method != s.method || r.URL.Path != s.path || r.Header.Get("Authorization") != "Bearer stand-in" {
		t.Errorf("capacity stand-in got %s %s, want authorized %s %s", r.Method, r.URL.Path, s.method, s.path)
	}
	if s.check != nil {
		s.check(r)
	}
	if s.status == 0 {
		dropCapacityConnection(t, w)
		return
	}
	if s.status == -1 {
		w.Header().Set("Content-Length", "99")
		s.status = http.StatusOK
	}
	w.WriteHeader(s.status)
	if _, err := io.WriteString(w, s.body); err != nil {
		t.Error(err)
	}
}

func dropCapacityConnection(t *testing.T, w http.ResponseWriter) {
	t.Helper()
	conn, _, err := http.NewResponseController(w).Hijack()
	if err != nil {
		t.Error(err)
		return
	}
	_ = conn.Close()
}

func capacityGet(status int, body string) capacityStep {
	return capacityStep{method: http.MethodGet, path: standInPath, status: status, body: body}
}

func capacityDelete(status int) capacityStep {
	return capacityStep{method: http.MethodDelete, path: standInPath, status: status}
}

func capacityObject(uid, state, token, execution string) string {
	return fmt.Sprintf(`{"uid":%q,"state":%q,"tags":{%q:%q},"operation":{"executionId":%q}}`, uid, state, createTokenKey, token, execution)
}

func capacityOwned(state, execution string) string {
	return capacityObject("blocker-uid", state, standInToken, execution)
}

func capacityPost(t *testing.T, status int, body string) capacityStep {
	t.Helper()
	return capacityStep{method: http.MethodPost, path: clusterCollection, status: status, body: body, check: func(r *http.Request) {
		var got struct {
			ID, DisplayName, ClusterType string
			Tags                         map[string]string
			NodePools                    []capacityPool
		}
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Error(err)
			return
		}
		if got.ID != standInID || got.DisplayName != standInID || got.ClusterType != "/v1/type" || got.Tags[createTokenKey] != standInToken {
			t.Error("blocker POST didn't preserve its identity, type and token")
		}
		if len(got.NodePools) != 1 || got.NodePools[0] != (capacityPool{ID: "pool", Count: 2}) {
			t.Errorf("blocker POST pool = %v, want pool with two nodes", got.NodePools)
		}
	}}
}

func capacityCancel(t *testing.T, execution string, status int) capacityStep {
	t.Helper()
	return capacityStep{method: http.MethodPost, path: standInPath + "/cancel", status: status, check: func(r *http.Request) {
		var got map[string]string
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil || got["executionId"] != execution {
			t.Errorf("cancel payload = %v, want execution %q: %v", got, execution, err)
		}
	}}
}
