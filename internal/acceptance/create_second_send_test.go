package acceptance

import (
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// secondSend answers the first creates of a collection itself. Once answers
// runs out, creates reach the fake.
type secondSend struct {
	t          *testing.T
	collection string
	answers    []func(http.ResponseWriter)

	mu   sync.Mutex
	sent int
	path string // of the object the creates name
}

func createAnswered(status int, body string) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if _, err := io.WriteString(w, body); err != nil {
			dropConnection(w)
		}
	}
}

func (s *secondSend) intercept(w http.ResponseWriter, req *http.Request) bool {
	if req.Method != http.MethodPost || !strings.HasSuffix(req.URL.Path, s.collection) {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sent++
	if s.sent > len(s.answers) {
		return false
	}
	body, err := io.ReadAll(req.Body)
	if err != nil {
		s.t.Error(err)
	}
	var named struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(body, &named); err != nil || named.ID == "" {
		s.t.Errorf("the create names no ID (%v)", err)
	}
	s.path = req.URL.Path + "/" + named.ID
	s.answers[s.sent-1](w)
	return true
}

func (s *secondSend) creates() (sent int, path string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sent, s.path
}

// Both creates end without an object. The error says that two were sent and
// what the platform said to the second, and the next apply makes the object.
func TestAccCreate_ErrorAfterTheSecondSendIsTrue(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it answers creates in front of the fake")
	kind := unreadKinds()[0]
	for _, tc := range []struct {
		name    string
		answers []func(http.ResponseWriter)
		says    []string
		never   string
	}{
		{"no-id-twice", []func(http.ResponseWriter){createAnswered(200, "{}"), createAnswered(200, "{}")},
			[]string{"sent the create more than once"}, "did not send another create"},
		{"refused", []func(http.ResponseWriter){dropConnection, createAnswered(422, `{"error":{"code":422,"message":"not today"}}`)},
			[]string{"the platform refused that create", "not today", "may still have accepted the first one"}, "accepted one of them"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := &secondSend{t: t, collection: kind.collection, answers: tc.answers}
			name := dashed("second", tc.name)
			c, _, config := newBesideRun(t, kind, name)
			proxyClusterRequests(t, c, nil, s.intercept)
			beside := projectAPIPath("/networking/networks/" + name + "-beside")
			besideUID := fakeUID(t, beside)
			c.write(config)
			out, code := c.runCode("apply", "-auto-approve")
			sent, path := s.creates()
			if code != 1 || sent != 2 {
				t.Fatalf("apply exited %d after %d creates, want 1 after 2:\n%s", code, sent, out)
			}
			mustSay(t, "apply", out, tc.says...)
			if strings.Contains(strings.Join(strings.Fields(strings.ReplaceAll(out, "│", " ")), " "), tc.never) {
				t.Errorf("the error says %q:\n%s", tc.never, out)
			}
			c.step("apply again", 0, "0 destroyed", "apply", "-auto-approve")
			c.step("plan", 0, "No changes", "plan", "-detailed-exitcode")
			if got := fakeUID(t, beside); got != besideUID {
				t.Errorf("the network beside it went from %s to %s", besideUID, got)
			}
			c.must("destroy", "-auto-approve")
			awaitFakeGone(t, path)
			requireNoManagedState(t, c)
		})
	}
}

// The second create gets a 503, and the read before the transport sends it once
// more fails. Two creates were sent, so the error doesn't say that the second
// never left or that only the first may have been accepted.
func TestAccCreate_ErrorAfterAStoppedResendCountsBothCreates(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it answers creates in front of the fake")
	kinds := unreadKinds()
	at := slices.IndexFunc(kinds, func(k unreadKind) bool { return k.name == "peering" })
	if at < 0 {
		t.Fatal("unreadKinds has no peering")
	}
	kind, name := kinds[at], "second-stopped-peering"
	var deferred atomic.Bool
	s := &secondSend{t: t, collection: kind.collection, answers: []func(http.ResponseWriter){dropConnection,
		func(w http.ResponseWriter) {
			deferred.Store(true)
			createAnswered(503, `{"error":{"code":503,"message":"later"}}`)(w)
		}}}
	c, _, config := newBesideRun(t, kind, name)
	proxyClusterRequests(t, c, nil, func(w http.ResponseWriter, req *http.Request) bool {
		if req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, kind.collection+"/"+name) && deferred.CompareAndSwap(true, false) {
			createAnswered(403, `{"error":{"code":403,"message":"not allowed"}}`)(w)
			return true
		}
		return s.intercept(w, req)
	})
	beside := projectAPIPath("/networking/networks/" + name + "-beside")
	besideUID := fakeUID(t, beside)
	c.write(config)
	out, code := c.runCode("apply", "-auto-approve")
	sent, path := s.creates()
	if code != 1 || sent != 2 {
		t.Fatalf("apply exited %d after %d creates, want 1 after 2:\n%s", code, sent, out)
	}
	mustSay(t, "apply", out, "It was sent again", "may still have accepted one of them")
	flat := strings.Join(strings.Fields(strings.ReplaceAll(out, "│", " ")), " ")
	for _, lie := range []string{"couldn't send it again", "accepted the first create"} {
		if strings.Contains(flat, lie) {
			t.Errorf("two creates were sent, and the error says %q:\n%s", lie, out)
		}
	}
	c.step("apply again", 0, "0 destroyed", "apply", "-auto-approve")
	c.step("plan", 0, "No changes", "plan", "-detailed-exitcode")
	if got := fakeUID(t, beside); got != besideUID {
		t.Errorf("the network beside it went from %s to %s", besideUID, got)
	}
	c.must("destroy", "-auto-approve")
	awaitFakeGone(t, path)
	requireNoManagedState(t, c)
}
