package acceptance

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// lingering shows one object as `deleting` for a while after its DELETE.
type lingering struct {
	t    *testing.T
	path string

	mu   sync.Mutex
	body map[string]any
	end  time.Time
}

func (l *lingering) intercept(w http.ResponseWriter, req *http.Request) bool {
	if req.URL.Path != l.path {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	switch {
	case req.Method == http.MethodDelete && l.body == nil:
		_, body, err := readFake(l.path)
		if err == nil {
			err = json.Unmarshal(body, &l.body)
		}
		if err != nil {
			l.t.Error(err)
		}
		l.body["state"] = "deleting"
		l.end = time.Now().Add(45 * time.Second)
	case req.Method == http.MethodGet && time.Now().Before(l.end):
		body, err := json.Marshal(l.body)
		if err != nil {
			l.t.Error(err)
		}
		createAnswered(http.StatusOK, string(body))(w)
		return true
	}
	return false
}

// The first create is lost. The second is refused for quota that a delete of
// the same apply gives back at that moment. Looking for the first one takes
// longer than the quota does, so the create is sent once more after that.
func TestAccCreate_SecondSendGetsTheRoomOfADelete(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it answers creates in front of the fake")
	details, err := json.Marshal(quotaDetail(1, 2, 2))
	if err != nil {
		t.Fatal(err)
	}
	full := createAnswered(http.StatusConflict, `{"error":{"code":409,"message":"no room","reason":"QUOTA_EXCEEDED","details":`+string(details)+`}}`)
	for _, tc := range []struct{ name, resourceType, collection string }{
		{"cluster", clusterType, "/compute/clusters"},
		{"group", instanceGroupType, "/compute/instance-groups"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			name := "acc-second-room-" + tc.name
			gone := strings.Replace(instanceGroupConfig(name+"-gone", 1), `"test"`, `"gone"`, 1)
			beside := strings.Replace(clusterConfig(name+"-beside", 1), `"test"`, `"beside"`, 1)
			s := &secondSend{t: t, collection: tc.collection, answers: []func(http.ResponseWriter){dropConnection, full}}
			l := &lingering{t: t, path: projectAPIPath("/compute/instance-groups/" + name + "-gone")}
			c := newCLIRun(t)
			c.destroyOnCleanup()
			c.write(beside + gone)
			c.must("apply", "-auto-approve")
			bystander := c.heldUID(clusterType + ".beside")
			proxyClusterRequests(t, c, nil, func(w http.ResponseWriter, req *http.Request) bool {
				return l.intercept(w, req) || s.intercept(w, req)
			})
			c.write(beside + lateRoomConfig(tc.resourceType, name, ""))
			out, code := c.runCode("apply", "-auto-approve")
			if sent, _ := s.creates(); code != 0 || sent != 3 {
				t.Fatalf("apply exited %d after %d creates, want 0 after 3:\n%s", code, sent, out)
			}
			mustSay(t, "apply", out, "create succeeded after waiting for capacity", "QUOTA_EXCEEDED", "1 time(s)", "1 added, 0 changed, 1 destroyed")
			c.step("plan", 0, "No changes", "plan", "-detailed-exitcode")
			if uid := c.heldUID(clusterType + ".beside"); uid != bystander {
				t.Errorf("the cluster beside it went from %s to %s", bystander, uid)
			}
			c.must("destroy", "-auto-approve")
			requireNoManagedState(t, c)
		})
	}
}
