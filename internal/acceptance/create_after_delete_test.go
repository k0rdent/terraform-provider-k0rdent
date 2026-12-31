package acceptance

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// lateRoom answers the creates of one kind as a platform that hasn't given
// back the room of a deleted object yet.
type lateRoom struct {
	t       *testing.T
	mu      sync.Mutex
	refuse  int
	status  int
	reason  string
	details []map[string]any
	sent    int
}

func (l *lateRoom) intercept(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/compute/clusters") && !strings.HasSuffix(r.URL.Path, "/compute/instance-groups") {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.sent++
	if l.refuse == 0 {
		return false
	}
	l.refuse--
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(l.status)
	if err := json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{
		"code": l.status, "message": "no room", "reason": l.reason, "requestId": "late-room", "details": l.details}}); err != nil {
		l.t.Errorf("answer the refused create: %v", err)
	}
	return true
}

// next sets the refusals of the next apply and starts its count at zero.
func (l *lateRoom) next(refuse int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.refuse, l.sent = refuse, 0
}

func (l *lateRoom) creates() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.sent
}

func quotaDetail(requested, limit, used int) []map[string]any {
	room := max(0, limit-used)
	return []map[string]any{{"reason": "QUOTA_EXCEEDED", "message": "node_count", "metadata": map[string]any{
		"dimension": "node_count", "requested": requested, "admissible": room, "bindingScope": "project",
		"scopes": []map[string]any{
			{"scope": "tenant", "targetId": "acme", "limit": 100, "used": used, "headroom": 100 - used},
			{"scope": "project", "targetId": accProject, "limit": limit, "used": used, "headroom": room},
		},
	}}}
}

func lateRoomConfig(resourceType, name, extra string) string {
	config := clusterConfig(name, 1)
	if resourceType == instanceGroupType {
		config = instanceGroupConfig(name, 1)
	}
	return inLast(config, "  allow_replace = true\n"+extra)
}

func newLateRoomRun(t *testing.T, room *lateRoom) *cliRun {
	t.Helper()
	room.t = t
	c := newCLIRun(t)
	proxyClusterRequests(t, c, nil, room.intercept)
	c.destroyOnCleanup()
	return c
}

func TestAccCreate_AfterADeleteWaitsForItsRoom(t *testing.T) {
	fakeOnly(t, "it refuses creates in front of the fake")
	t.Parallel()
	for _, tc := range []struct {
		name, resourceType, extra string
		status                    int
		reason                    string
		details                   []map[string]any
	}{
		{"cluster", clusterType, "", http.StatusConflict, "QUOTA_EXCEEDED", quotaDetail(1, 2, 2)},
		{"cluster-token", clusterType, "  create_token = \"acc-late-room-token-0001\"\n", http.StatusConflict, "QUOTA_EXCEEDED", quotaDetail(1, 2, 2)},
		{"cluster-no-details", clusterType, "", http.StatusConflict, "QUOTA_EXCEEDED", nil},
		{"cluster-host", clusterType, "", http.StatusUnprocessableEntity, "INSUFFICIENT_CAPACITY",
			[]map[string]any{{"reason": "INSUFFICIENT_CAPACITY", "message": "no host has room"}}},
		{"group", instanceGroupType, "", http.StatusConflict, "QUOTA_EXCEEDED", quotaDetail(1, 2, 2)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			room := &lateRoom{status: tc.status, reason: tc.reason, details: tc.details}
			c := newLateRoomRun(t, room)
			address := tc.resourceType + ".test"
			name := "acc-late-" + tc.name
			other := strings.Replace(clusterConfig(name+"-other", 1), `"test"`, `"other"`, 1)
			c.write(lateRoomConfig(tc.resourceType, name+"-a", tc.extra) + other)
			c.must("apply", "-auto-approve")
			old, bystander := c.heldUID(address), c.heldUID(clusterType+".other")

			c.write(lateRoomConfig(tc.resourceType, name+"-b", tc.extra) + other)
			room.next(2)
			out, code := c.runCode("apply", "-auto-approve")
			if code != 0 {
				t.Fatalf("apply exited %d after the room came back:\n%s", code, out)
			}
			mustSay(t, "apply", out, "create succeeded after waiting for capacity", tc.reason, "2 time(s)", "1 added, 0 changed, 1 destroyed")
			if n := room.creates(); n != 3 {
				t.Errorf("the apply sent %d creates, want 3", n)
			}
			if uid := c.heldUID(address); uid == "" || uid == old {
				t.Errorf("state holds UID %q after the replacement of %q", uid, old)
			}
			if uid := c.heldUID(clusterType + ".other"); uid != bystander {
				t.Errorf("the other cluster's UID went from %q to %q", bystander, uid)
			}
			c.step("plan after the wait", 0, "No changes", "plan", "-detailed-exitcode")
			c.must("destroy", "-auto-approve")
			requireNoManagedState(t, c)
		})
	}
}

func TestAccCreate_AfterADeleteStopsAtARefusalThatStays(t *testing.T) {
	fakeOnly(t, "it refuses creates in front of the fake")
	t.Parallel()
	for _, tc := range []struct {
		name    string
		reason  string
		details []map[string]any
		// apart puts the delete in an apply of its own.
		apart bool
	}{
		{"others-use-it", "QUOTA_EXCEEDED", quotaDetail(1, 5, 8), false},
		{"above-the-limit", "QUOTA_EXCEEDED", quotaDetail(3, 2, 0), false},
		{"unassigned", "QUOTA_UNASSIGNED", nil, false},
		{"no-delete", "QUOTA_EXCEEDED", quotaDetail(1, 2, 2), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			room := &lateRoom{status: http.StatusConflict, reason: tc.reason, details: tc.details}
			c := newLateRoomRun(t, room)
			name := "acc-stays-" + tc.name
			c.write(lateRoomConfig(clusterType, name+"-a", ""))
			c.must("apply", "-auto-approve")
			if tc.apart {
				c.must("destroy", "-auto-approve")
			}
			c.write(lateRoomConfig(clusterType, name+"-b", ""))
			room.next(100)
			out, code := c.runCode("apply", "-auto-approve")
			if code != 1 {
				t.Fatalf("apply exited %d, want 1:\n%s", code, out)
			}
			mustSay(t, "apply", out, "Could not create the cluster", tc.reason)
			if strings.Contains(out, "sent the create again") || room.creates() != 1 {
				t.Errorf("the apply sent %d creates, want 1:\n%s", room.creates(), out)
			}
			room.next(0)
			c.must("apply", "-auto-approve")
			c.must("destroy", "-auto-approve")
			requireNoManagedState(t, c)
		})
	}
}

func TestAccCreate_AfterADeleteGivesUpAndTheNextApplyWorks(t *testing.T) {
	fakeOnly(t, "it refuses creates in front of the fake")
	t.Parallel()
	room := &lateRoom{status: http.StatusConflict, reason: "QUOTA_EXCEEDED", details: quotaDetail(1, 2, 2)}
	c := newLateRoomRun(t, room)
	c.write(lateRoomConfig(clusterType, "acc-late-never-a", ""))
	c.must("apply", "-auto-approve")
	c.write(lateRoomConfig(clusterType, "acc-late-never-b", ""))
	room.next(100)
	start := time.Now()
	out, code := c.runCode("apply", "-auto-approve")
	if took := time.Since(start); code != 1 || took > 100*time.Second {
		t.Fatalf("apply exited %d after %s, want 1 in about a minute:\n%s", code, took, out)
	}
	mustSay(t, "apply", out, "Could not create the cluster", "sent the create again", "apply again")
	if n := room.creates(); n < 3 || n > 12 {
		t.Errorf("the apply sent %d creates, want a few", n)
	}
	room.next(0)
	c.step("apply again", 0, "1 added, 0 changed, 0 destroyed", "apply", "-auto-approve")
	c.must("destroy", "-auto-approve")
	requireNoManagedState(t, c)
}
