//go:build unix

package acceptance

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

// lostCreate is a create whose answer is lost, with every read of the object
// failing until the apply ends. No row is saved, so only its name and its
// create token lead the next run to the object.
type lostCreate struct {
	interruptedPost
	tc      generatedCreateCase // with names of this run's own
	id      string              // the configured ID, empty when a create token derives it
	address string
	object  string // the object's path, empty when the platform made none
	uid     string

	lostReads atomic.Int32 // reads of the object that got no answer
}

func loseCreate(t *testing.T, tc generatedCreateCase, withID, landed bool, sig syscall.Signal) *lostCreate {
	t.Helper()
	u := &lostCreate{address: tc.resource + ".test"}
	u.c, u.recorder = newCLIRun(t), newPipelineRecorder(t, endpoint)
	// Each run needs a parent and a create token of its own.
	own := "lost-" + u.recorder.endpoint[strings.LastIndex(u.recorder.endpoint, ":")+1:] + "-"
	for _, s := range []*string{&tc.parent, &tc.collection, &tc.fields} {
		*s = strings.ReplaceAll(*s, "acc-derived-", own)
	}
	u.tc = tc
	if withID {
		u.id = own + tc.name
	}
	u.c.addEnv(provider.EnvVar("ENDPOINT"), u.recorder.endpoint)
	u.c.addEnv("TF_VAR_create_token", own+"token")
	if tc.parent != "" {
		u.c.write(tc.parent)
		u.c.must("apply", "-auto-approve")
	}
	u.configure("unanswered", "")
	if !landed {
		defer u.recorder.interceptWrite(t, http.MethodPost, tc.collection, http.StatusBadGateway)()
	}
	made := u.losesAnswers(sig)
	u.start(t)
	out := <-u.done
	u.recorder.setResponseEdit(nil)
	if id, ok := made.Load().(string); ok {
		u.object = tc.collection + "/" + id
		t.Cleanup(func() { removeInterruptedReplacementFromFake(t, u.object) })
		awaitSettled(t, u.object)
		u.uid = fakeUID(t, u.object)
	}
	if n := u.creates(tc.collection); landed == (u.object == "") || n != 1 || !strings.HasSuffix(out, "exit status 1") {
		t.Fatalf("the platform made %q from %d creates, want one unanswered create and exit 1:\n%s", u.object, n, out)
	}
	u.reportsTheLoss(t, out, landed, sig != 0)
	u.requireNoRow(t)
	return u
}

// reportsTheLoss checks that the run reported an unknown create outcome and
// that no read resolved it. A signal can interrupt the run while it waits for
// the create response or before it sends the read.
func (u *lostCreate) reportsTheLoss(t *testing.T, out string, landed, stopped bool) {
	t.Helper()
	lost := u.lostReads.Load()
	says := []string{"Error: Could not create the", "back after its create"}
	switch {
	case !landed:
		says = says[:1]
	case stopped && strings.Contains(out, "Could not confirm the"):
		says = []string{"Error: Could not confirm the", "got no answer"}
	}
	if stopped {
		says = append(says, "execution halted")
	}
	if landed && lost == 0 && stopped {
		says = append(says, "context canceled") // It never sent the read.
	} else if landed != (lost != 0) {
		t.Errorf("%d reads of the object got no answer:\n%s", lost, out)
	}
	mustSay(t, "the create without an answer", out, says...)
}

// losesAnswers drops the create response after the signal and subsequent read
// responses for the object. It returns an atomic value that holds the captured
// ID.
func (u *lostCreate) losesAnswers(sig syscall.Signal) *atomic.Value {
	var id atomic.Value
	u.recorder.setResponseEdit(func(resp *http.Response) error {
		switch {
		case resp.Request.Method == http.MethodPost && resp.Request.URL.Path == u.tc.collection:
			var made struct{ ID string }
			if err := json.NewDecoder(resp.Body).Decode(&made); err != nil {
				return err
			}
			id.Store(made.ID)
			if sig != 0 {
				u.signal(sig)
			}
			return errors.New("the answer is lost")
		case resp.Request.Method == http.MethodGet && id.Load() != nil && resp.Request.URL.Path == fmt.Sprint(u.tc.collection, "/", id.Load()):
			u.lostReads.Add(1)
			return errors.New("no read gets an answer")
		}
		return nil
	})
	return &id
}

// configure writes the same create with this display name and these extra fields.
func (u *lostCreate) configure(display, extra string) {
	u.c.t.Helper()
	fields := extra + u.tc.fields
	if u.id != "" {
		fields = fmt.Sprintf("  id = %q\n", u.id) + fields
	}
	u.c.write(u.tc.parent + generatedCreateConfig(u.tc.resource, display, fields, u.id == ""))
}

func (u *lostCreate) requireNoRow(t *testing.T) {
	t.Helper()
	if u.tc.parent == "" {
		requireNoManagedState(t, u.c)
	} else if rows := u.rows(t); slices.Contains(rows, u.address) {
		t.Fatalf("state holds %v, want no row for the object", rows)
	}
}

// takesOver runs apply and checks that state records the object from the
// interrupted create without a second create request.
func (u *lostCreate) takesOver(t *testing.T, args ...string) {
	t.Helper()
	u.c.step("take the object over", 0, "1 added, 0 changed, 0 destroyed", append([]string{"apply", "-auto-approve"}, args...)...)
	u.c.step("the next plan", 0, "No changes", "plan", "-detailed-exitcode")
	if held, live := u.c.heldUID(u.address), fakeUID(t, u.object); held != u.uid || live != u.uid {
		t.Errorf("state holds uid %s and the platform %s, want %s in both", held, live, u.uid)
	}
	if n := u.creates(u.tc.collection); n != 1 {
		t.Errorf("sent %d creates to %s, want 1", n, u.tc.collection)
	}
}

// leavesOnDestroy runs destroy without a state row for the object and checks
// that the provider sends no writes to it.
func (u *lostCreate) leavesOnDestroy(t *testing.T, args ...string) {
	t.Helper()
	args = append([]string{"destroy", "-auto-approve"}, args...)
	if u.tc.parent != "" {
		args = append(args, "-target="+u.address) // Otherwise destroy includes the parent.
	}
	u.c.leaves(u.object, 0, "No objects need to be destroyed", args...)
	u.requireNoRow(t)
}

// finishes runs next after a lost create, until the object is destroyed.
func (u *lostCreate) finishes(t *testing.T, next string) {
	t.Helper()
	switch next {
	case "apply":
		u.takesOver(t)
	case "apply-no-refresh":
		u.takesOver(t, withoutRefresh)
	case "destroy":
		u.leavesOnDestroy(t)
		u.takesOver(t)
	case "destroy-no-refresh":
		u.leavesOnDestroy(t, withoutRefresh)
		u.takesOver(t)
	case "adopt":
		// A configured ID alone doesn't show who made the object.
		u.c.leaves(u.object, 1, adoptLine(u.uid), "apply", "-auto-approve")
		u.requireNoRow(t)
		u.configure("unanswered", "  "+adoptLine(u.uid)+"\n")
		u.takesOver(t)
		u.configure("unanswered", "")
		u.c.leaves(u.object, 0, "0 added, 1 changed, 0 destroyed", "apply", "-auto-approve")
	default:
		t.Fatalf("no such run: %s", next)
	}
	u.c.deletesOnce(u.object)
}

func TestAccUnansweredCreate_NextRunFinishesIt(t *testing.T) {
	fakeOnly(t, "it loses the fake's answers")
	t.Parallel()
	signals := map[string]syscall.Signal{"lost": 0, "sigterm": syscall.SIGTERM, "sigint": syscall.SIGINT}
	for _, tc := range generatedCreateCases() {
		for how, sig := range signals {
			for _, next := range []string{"apply", "destroy", "apply-no-refresh", "destroy-no-refresh", "adopt"} {
				if how != "sigterm" && next != "apply" && next != "destroy" {
					continue // What stopped the create makes no difference here.
				}
				t.Run(tc.name+"/"+how+"/"+next, func(t *testing.T) {
					t.Parallel()
					loseCreate(t, tc, next == "adopt", true, sig).finishes(t, next)
				})
			}
		}
		t.Run(tc.name+"/not made", func(t *testing.T) {
			t.Parallel()
			u := loseCreate(t, tc, false, false, 0)
			u.c.must("apply", "-auto-approve")
			u.c.step("the next plan", 0, "No changes", "plan", "-detailed-exitcode")
			if n := u.creates(u.tc.collection); n != 2 {
				t.Errorf("sent %d creates to %s, want the lost one and one more", n, u.tc.collection)
			}
			u.c.must("destroy", "-auto-approve")
		})
	}
}

// TestAccUnansweredCreate_LeavesAnotherObjectAlone checks ownership when
// another object reuses a name. A configured token must match the object's tag.
// A legacy receipt and the configured ID alone don't authorize takeover.
func TestAccUnansweredCreate_LeavesAnotherObjectAlone(t *testing.T) {
	fakeOnly(t, "it loses the fake's answers and edits tags")
	t.Parallel()
	for _, tc := range generatedCreateCases() {
		if tc.resource != networkType && tc.resource != securityGroupType {
			continue // The API changes no tags on the others.
		}
		for _, tag := range []string{"create-token", "create-receipt"} {
			t.Run(tc.name+"/"+tag, func(t *testing.T) {
				t.Parallel()
				u := loseCreate(t, tc, tag == "create-receipt", true, 0)
				if err := patchFake(u.object, `{"tags": {"terraform-provider-k0rdent/`+tag+`": "theirs"}}`); err != nil {
					t.Fatal(err)
				}
				awaitSettled(t, u.object)
				says := setBackToken
				if tag == "create-receipt" {
					says = adoptLine(u.uid)
				}
				u.c.leaves(u.object, 1, says, "apply", "-auto-approve")
				u.leavesOnDestroy(t)
				u.leavesOnDestroy(t, withoutRefresh)
				u.c.must("plan", "-out=saved")
				u.c.leaves(u.object, 1, says, "apply", "saved")
				u.configure("changed", "")
				u.c.leaves(u.object, 1, says, "apply", "-auto-approve", withoutRefresh)
				u.requireNoRow(t)
				if n := u.creates(u.tc.collection); n != 1 {
					t.Errorf("sent %d creates to %s, want 1", n, u.tc.collection)
				}
			})
		}
	}
}
