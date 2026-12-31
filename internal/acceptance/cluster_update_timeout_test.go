//go:build unix

package acceptance

import (
	"net/http"
	"strings"
	"testing"
)

// An upgrade and a pool resize that outlast timeouts.update leave the cluster
// in state, untainted. Later applies wait for the same operation, however
// often they time out too, and neither the cluster nor the one beside it is
// replaced.
func TestAccClusterUpdateTimeout_GoesOnWithoutAReplacement(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it holds an operation the fake runs")
	upgraded, grown := beforeTokenChange(), beforeTokenChange()
	upgraded.version = 2
	grown.workers = 3
	for _, tc := range []struct {
		name  string
		after clusterChange
		held  func(*http.Request) bool
	}{
		{"upgrade", upgraded, upgradeRequest},
		{"resize", grown, scaleRequest},
	} {
		for _, then := range []string{"apply", "destroy"} {
			t.Run(tc.name+"/"+then, func(t *testing.T) {
				t.Parallel()
				name := "slow-" + tc.name + "-" + then
				beside := name + "-beside"
				other := strings.NewReplacer(`"test"`, `"beside"`, `"a"`, `"beside"`).Replace(beforeTokenChange().config(beside))
				c := newCLIRun(t)
				h := holdOperation(t, c, name, false, tc.held)
				c.write(beforeTokenChange().config(name) + other)
				c.must("apply", "-auto-approve")
				uid, besideUID := fakeUID(t, clusterAPIPath(name)), fakeUID(t, clusterAPIPath(beside))

				config := tc.after.config(name) + other
				short := withUpdateTimeout(tc.after.config(name), "2s") + other
				h.stop(t, c, short, 0)
				if state := c.must("show", "-no-color"); strings.Contains(state, "(tainted)") {
					t.Fatalf("the timed-out update tainted a cluster:\n%s", state)
				}
				if then == "destroy" {
					c.step("destroy", 0, "", "destroy", "-auto-approve")
					awaitFakeGone(t, clusterAPIPath(name))
					awaitFakeGone(t, clusterAPIPath(beside))
					return
				}
				c.step("time out again", 1, "timed out waiting", "apply", "-auto-approve")
				c.write(config)
				plan := c.must("plan", "-no-color")
				if strings.Contains(plan, "must be replaced") || strings.Contains(plan, "will be destroyed") {
					t.Fatalf("the plan after the timeout replaces a cluster:\n%s", plan)
				}
				h.settlesAfter(4)
				c.step("apply again", 0, "", "apply", "-auto-approve")
				requireInferenceVersion(t, name, tc.after.version)
				c.step("plan after it", 0, "No changes", "plan", "-detailed-exitcode")
				if got := fakeUID(t, clusterAPIPath(name)); got != uid {
					t.Errorf("the cluster went from uid %s to %s", uid, got)
				}
				if got := fakeUID(t, clusterAPIPath(beside)); got != besideUID {
					t.Errorf("the cluster beside it went from uid %s to %s", besideUID, got)
				}
				c.step("destroy", 0, "", "destroy", "-auto-approve")
				awaitFakeGone(t, clusterAPIPath(name))
				awaitFakeGone(t, clusterAPIPath(beside))
			})
		}
	}
}
