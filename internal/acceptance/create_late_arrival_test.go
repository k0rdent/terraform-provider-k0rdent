package acceptance

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
)

// lateCreate sits in front of the fake. It drops the connection of the first
// create sent to collection, and delivers that create to the fake when arrives
// says so.
type lateCreate struct {
	t          *testing.T
	collection string
	arrives    lateArrival
	// hide is how many reads miss the object once it's there.
	hide int

	mu       sync.Mutex
	sent     int
	statuses []int // of every create the fake answered, in order
	first    *http.Request
	body     []byte
	path     string // of the object that both creates name
	reads    int    // of path since the last create that reached the fake or was dropped
}

type lateArrival int

const (
	neverArrives lateArrival = iota
	arrivesWhileLooking
	arrivesBeforeSecond
	arrivesAfterSecond
)

func (l *lateCreate) deliver(first bool, header http.Header, path string, body []byte) (*http.Response, []byte) {
	req, err := http.NewRequest(http.MethodPost, endpoint+path, bytes.NewReader(body))
	if err != nil {
		l.t.Error(err)
		return nil, nil
	}
	req.Header = header.Clone()
	resp, err := currentAcceptanceAPI().client.Do(req)
	if err != nil {
		l.t.Error(err)
		return nil, nil
	}
	defer func() { _ = resp.Body.Close() }()
	answer, err := io.ReadAll(resp.Body)
	if err != nil {
		l.t.Error(err)
	}
	l.statuses = append(l.statuses, resp.StatusCode)
	if first {
		l.first = nil
	}
	return resp, answer
}

func (l *lateCreate) deliverFirst() {
	if l.first != nil {
		l.deliver(true, l.first.Header, l.first.URL.Path, l.body)
		l.reads = 0
	}
}

func (l *lateCreate) intercept(w http.ResponseWriter, req *http.Request) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if req.Method == http.MethodGet && l.path != "" && req.URL.Path == l.path {
		return l.read(w)
	}
	if req.Method != http.MethodPost || !strings.HasSuffix(req.URL.Path, l.collection) {
		return false
	}
	body, err := io.ReadAll(req.Body)
	if err != nil {
		l.t.Error(err)
	}
	l.sent++
	if l.sent == 1 {
		var made struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(body, &made); err != nil || made.ID == "" {
			l.t.Errorf("the create names no ID (%v)", err)
		}
		l.first, l.body, l.path = req.Clone(l.t.Context()), body, req.URL.Path+"/"+made.ID
		dropConnection(w)
		return true
	}
	if l.arrives == arrivesBeforeSecond {
		l.deliverFirst()
	}
	resp, answer := l.deliver(false, req.Header, req.URL.Path, body)
	if l.arrives == arrivesAfterSecond {
		l.deliverFirst()
	}
	if resp == nil {
		return false
	}
	w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
	w.WriteHeader(resp.StatusCode)
	if _, err := w.Write(answer); err != nil {
		l.t.Logf("answering for the fake: %v", err)
	}
	return true
}

func (l *lateCreate) read(w http.ResponseWriter) bool {
	l.reads++
	if l.arrives == arrivesWhileLooking && l.reads == 5 {
		l.deliverFirst()
	}
	if len(l.statuses) == 0 || l.reads > l.hide {
		return false
	}
	status, body, err := readFake(l.path + "-absent")
	if err != nil {
		status = http.StatusInternalServerError
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if _, err := w.Write(body); err != nil {
		l.t.Logf("answering for the fake: %v", err)
	}
	return true
}

// A create whose connection drops is looked for, then sent once more under the
// same ID. Whenever the first one arrives, one object is made, and it's the one
// in state.
func TestAccCreate_DroppedCreateMakesOneObject(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it holds a create back in front of the fake")
	for _, kind := range unreadKinds() {
		everyArrival := slices.Contains([]string{"network", "cluster", "instance-group", "project"}, kind.name)
		for _, tc := range []struct {
			name     string
			arrives  lateArrival
			sent     int
			statuses []int
		}{
			{"while-looking", arrivesWhileLooking, 1, []int{201}},
			{"before-second", arrivesBeforeSecond, 2, []int{201, 409}},
			{"after-second", arrivesAfterSecond, 2, []int{201, 409}},
			{"never", neverArrives, 2, []int{201}},
		} {
			if !everyArrival && tc.arrives != arrivesWhileLooking && tc.arrives != arrivesBeforeSecond {
				continue
			}
			t.Run(kind.name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				l := &lateCreate{t: t, collection: kind.collection, arrives: tc.arrives}
				if tc.arrives == arrivesBeforeSecond {
					l.hide = 3
				}
				name := dashed("late", kind.name, tc.name)
				c, config := newLateRun(t, l, kind, name)
				beside := projectAPIPath("/networking/networks/" + name + "-beside")
				besideUID := fakeUID(t, beside)
				c.write(config)
				out, code := c.runCode("apply", "-auto-approve")
				l.mu.Lock()
				path, sent, statuses := l.path, l.sent, slices.Clone(l.statuses)
				l.mu.Unlock()
				if sent != tc.sent || !slices.Equal(statuses, tc.statuses) {
					t.Fatalf("%d creates sent, answered %v, want %d answered %v:\n%s", sent, statuses, tc.sent, tc.statuses, out)
				}
				uid := fakeUID(t, path)
				// Only the answer itself can show that an untagged object is this apply's.
				answered := tc.arrives == neverArrives || tc.arrives == arrivesAfterSecond
				if kind.adopts && !answered {
					if code != 1 {
						t.Fatalf("apply exited %d, want 1:\n%s", code, out)
					}
					mustSay(t, "apply", out, "adopt_uid", uid)
					c.write(strings.Replace(config, "  id = \""+name+"\"\n", "  id = \""+name+"\"\n  adopt_uid = \""+uid+"\"\n", 1))
					c.step("follow the advice", 0, "0 destroyed", "apply", "-auto-approve")
				} else if code != 0 {
					t.Fatalf("apply exited %d:\n%s", code, out)
				}
				if held := c.heldUID("k0rdent_" + kindType(kind) + ".it"); held != uid {
					t.Errorf("the row holds UID %q, want %q", held, uid)
				}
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
}
