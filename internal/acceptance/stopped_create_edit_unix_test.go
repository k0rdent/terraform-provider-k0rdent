//go:build unix

package acceptance

import (
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

// stoppedCreate is a cluster whose create was stopped, and the edit that comes
// with the next apply. The edit keeps the size unless workers says otherwise.
type stoppedCreate struct {
	name   string
	change func(*clusterChange)
}

var stoppedCreates = []stoppedCreate{
	{"version", func(s *clusterChange) { s.version = 4 }},
	{"name", func(s *clusterChange) { s.display = "after" }},
	{"storage", func(s *clusterChange) { s.storage = 200 }},
	{"token", func(s *clusterChange) { s.token = laterToken }},
	{"version and size", func(s *clusterChange) { s.version, s.workers = 4, 3 }},
}

// claims reports an edit that can go with a create whose answer was lost. State
// holds no cluster then, so the next apply claims it by its token. A claim needs
// the token and the sizes the create had. On another version it also needs every
// pool in the configuration.
func (tc stoppedCreate) claims(everyPool bool) bool {
	switch tc.name {
	case "name", "storage":
		return true
	case "version":
		return everyPool
	}
	return false
}

// withControlPlane adds the cluster's other pool to `node_pool`.
func withControlPlane(config string) string {
	return formatted(strings.Replace(config, "  node_pool = {\n", "  node_pool = {\n    \"control-plane\" = { node_count = 1 }\n", 1))
}

// stopTheCreate stops the first apply once the platform took its create.
// answered says whether the answer reached the provider.
func (tc stoppedCreate) stopTheCreate(t *testing.T, name string, answered, twoPools bool) (*cliRun, *heldOperation, string) {
	t.Helper()
	before := beforeTokenChange()
	after := before
	tc.change(&after)
	config, next := before.config(name), after.config(name)
	if twoPools {
		config, next = withControlPlane(config), withControlPlane(next)
	}
	c := newCLIRun(t)
	t.Cleanup(func() { cancelAndRemoveFromFake(t, name) })
	h := holdOperation(t, c, name, !answered, createRequest)
	h.stop(t, c, config, syscall.SIGTERM)
	c.write(next)
	return c, h, filepath.Join(c.dir, "saved")
}

// Nobody else touches the cluster. The next apply finishes the create and the
// edit at once, wherever the create got to.
func TestAccStoppedCreate_FinishesWithAnEdit(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it holds an operation the fake runs")
	for i, tc := range stoppedCreates {
		for _, answered := range []bool{true, false} {
			for _, twoPools := range []bool{false, true} {
				if !answered && !tc.claims(twoPools) {
					continue
				}
				for _, lands := range []string{"before the plan", "after the plan", "during the apply"} {
					t.Run(fmt.Sprintf("%s/answered %t/two pools %t/%s", tc.name, answered, twoPools, lands), func(t *testing.T) {
						t.Parallel()
						name := fmt.Sprintf("stopcreate-%d-%t-%t-%s", i, answered, twoPools, strings.ReplaceAll(lands, " ", "-"))
						c, h, saved := tc.stopTheCreate(t, name, answered, twoPools)
						land := func() {
							h.settlesAfter(0)
							untilState(t, h.path, "active")
						}
						if lands == "before the plan" {
							land()
						}
						c.must("plan", "-out="+saved)
						if lands == "after the plan" {
							land()
						}
						h.settlesAfter(6)
						writes := len(h.sent)
						c.step("apply the saved plan", 0, "", "apply", saved)
						var want []string
						if tc.name == "version and size" {
							want = []string{workersScale("workers", 3)}
						}
						if sent := h.scalesSince(writes); !slices.Equal(sent, want) {
							t.Errorf("the apply sent scales %v, want %v", sent, want)
						}
						c.step("plan after it", 0, "No changes", "plan", "-detailed-exitcode")
						destroyUnreferenced(c)
					})
				}
			}
		}
	}
}

// Somebody else scales the pool at some read of that apply. The apply never
// scales it back. It may go on only if it has nothing left to send.
func TestAccStoppedCreate_KeepsSomebodyElsesScale(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it holds an operation the fake runs")
	for i, tc := range stoppedCreates {
		for _, twoPools := range []bool{false, true} {
			for _, theirs := range []int{1, 4} {
				for at := range 20 {
					t.Run(fmt.Sprintf("%s/two pools %t/to %d/read %d", tc.name, twoPools, theirs, at), func(t *testing.T) {
						t.Parallel()
						name := fmt.Sprintf("stopkeep-%d-%t-%d-%d", i, twoPools, theirs, at)
						c, h, saved := tc.stopTheCreate(t, name, true, twoPools)
						c.must("plan", "-out="+saved) // It still reads the create as unfinished.
						h.settlesAfter(0)
						untilState(t, h.path, "active")
						writes, scaled := len(h.sent), 0
						h.laterAt, h.later = at, func() {
							untilState(t, h.path, "active")
							scaled = len(h.sent)
							mustSend(t, http.MethodPost, h.path+"/scale", workersScale("workers", theirs))
							untilState(t, h.path, "active")
						}
						out, code := c.runCode("apply", saved)
						reached := h.later == nil
						h.later = nil
						if !reached {
							scaled = len(h.sent)
						}
						if sent := h.scalesSince(max(scaled, writes)); len(sent) != 0 {
							t.Errorf("the apply sent scales %v over somebody else's:\n%s", sent, out)
						}
						if code != 0 {
							mustSay(t, "the refused apply", out, "lan again")
						}
						c.step("a new plan", 0, "", "apply", "-auto-approve")
						c.step("plan after it", 0, "No changes", "plan", "-detailed-exitcode")
						destroyUnreferenced(c)
					})
				}
			}
		}
	}
}
