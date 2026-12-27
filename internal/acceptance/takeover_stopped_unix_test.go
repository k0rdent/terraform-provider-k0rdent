//go:build unix

package acceptance

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A runner is lost after the platform accepted its create. The next run takes
// the object over by its token and is stopped at one of its requests, each in
// turn. It saves no row. The object is healthy, so the plain apply after that
// carries on with it and never deletes it.
//
// A takeover that nothing stops shows how many requests there are to stop at.
func TestAccCreateToken_TakeoverStoppedAtEachRequest(t *testing.T) {
	fakeOnly(t, "it stops the run at a request the fake answered")
	t.Parallel()
	for _, tc := range generatedCreateCases() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			whole := openTakeover(t, tc.name, 0)
			whole.finish(t)
			answers := whole.answers()
			if answers == 0 {
				t.Fatal("the takeover never asked for the object, so there's nothing to stop it at")
			}
			for request := range answers {
				t.Run(fmt.Sprintf("request-%d", request+1), func(t *testing.T) {
					t.Parallel()
					o := openTakeover(t, tc.name, request+1)
					stopAtAnswer(t, o.c, o.recorder, o.api, request)
					requireNoInstance(t, o.c, o.tc.resource)
					o.finish(t)
				})
			}
		})
	}
}

// openedTakeover is an object that a lost runner created, and the configuration
// that takes it over and changes its name.
type openedTakeover struct {
	c        *cliRun
	tc       generatedCreateCase
	recorder *pipelineRecorder
	api, uid string
	// from is the first request after the lost runner's.
	from int
	// taken is the first request after the takeover's.
	taken int
}

func openTakeover(t *testing.T, name string, n int) *openedTakeover {
	t.Helper()
	cases := generatedCreateCasesUnder(fmt.Sprintf("acc-takeover-%d", n))
	tc := cases[slices.IndexFunc(cases, func(tc generatedCreateCase) bool { return tc.name == name })]
	c := newCLIRun(t)
	applyGeneratedParent(t, c, tc)
	marker := fmt.Sprintf("acc-takeover-%s-%d", name, n)
	c.addEnv("TF_VAR_create_token", marker)
	recorder, admitted := recordGeneratedCreates(t, c, tc.collection)
	c.write(tc.parent + generatedCreateConfig(tc.resource, marker, tc.fields, true))
	id := killGeneratedCreate(t, c, recorder, admitted, tc.collection)
	api := tc.collection + "/" + id
	t.Cleanup(func() { removeGeneratedCreateFixture(t, api) })
	requireNoGeneratedRow(t, c, tc)
	if tc.edit {
		marker += "-edited"
	}
	c.write(tc.parent + generatedCreateConfig(tc.resource, marker, tc.fields, true))
	return &openedTakeover{c: c, tc: tc, recorder: recorder, api: api, uid: fakeUID(t, api), from: recorder.mark()}
}

// finish takes the object over with a plain apply. Nothing may have deleted the
// object or sent another create.
func (o *openedTakeover) finish(t *testing.T) {
	t.Helper()
	o.c.must("apply", "-auto-approve")
	o.taken = o.recorder.mark()
	for _, row := range o.recorder.snapshot()[o.from:] {
		if row.method == http.MethodDelete {
			t.Fatalf("a plain apply deleted the healthy %s: %s", o.tc.name, row)
		}
	}
	if held, live := o.c.heldUID(o.tc.resource+".test"), fakeUID(t, o.api); held != o.uid || live != o.uid {
		t.Fatalf("state holds UID %s and the platform has %s, want %s", held, live, o.uid)
	}
	requireGeneratedCreatePosts(t, o.recorder, o.tc.collection, http.StatusCreated)
	o.c.must("plan", "-detailed-exitcode")
	o.c.must("destroy", "-auto-approve")
}

// requireNoInstance checks that state holds no object of the type, tainted and
// deposed ones included. Terraform can write a resource without an instance
// when a stop comes before its create.
func requireNoInstance(t *testing.T, c *cliRun, resourceType string) {
	t.Helper()
	out, code := c.runCode("state", "pull")
	if code == 0 && strings.TrimSpace(out) == "" {
		return
	}
	var state struct {
		Resources []struct {
			Type      string
			Instances []json.RawMessage
		}
	}
	if err := json.Unmarshal([]byte(out), &state); code != 0 || err != nil {
		t.Fatalf("state pull exited %d: %v\n%s", code, err, out)
	}
	for _, row := range state.Resources {
		if row.Type == resourceType && len(row.Instances) != 0 {
			t.Fatalf("the stopped takeover left a row for the healthy %s:\n%s", resourceType, out)
		}
	}
}

// answers counts the answers about the object that the takeover got.
func (o *openedTakeover) answers() int {
	n := 0
	for _, row := range o.recorder.snapshot()[o.from:o.taken] {
		if row.path == o.api && row.status/100 == 2 {
			n++
		}
	}
	return n
}

// stopAtAnswer interrupts an apply while the answer to one of its requests for
// api is on its way, after letting the first ones through. An apply that ends
// before that wasn't stopped, and proves nothing.
func stopAtAnswer(t *testing.T, c *cliRun, recorder *pipelineRecorder, api string, skip int) {
	t.Helper()
	gate := recorder.holdAcceptedWrite(t, "", api)
	gate.skip = skip
	run := interruptedPost{c: c, recorder: recorder}
	run.start(t)
	select {
	case <-gate.accepted:
	case out := <-run.done:
		t.Fatalf("the takeover ended before request %d:\n%s", skip+1, out)
	case <-time.After(2 * time.Minute):
		t.Fatalf("the takeover neither ended nor sent request %d", skip+1)
	}
	run.signal(syscall.SIGINT)
	// An interrupted takeover gives its request up, so the apply ends without the
	// answer. A plan waits for it, and that is what the limit is for.
	run.stopsWithin(5 * time.Second)
	close(gate.release)
	t.Logf("the takeover stopped at request %d:\n%s", skip+1, <-run.done)
}
