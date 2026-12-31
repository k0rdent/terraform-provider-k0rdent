//go:build unix

package acceptance

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

// recoversLater makes the object read as active once the function it returns
// has run. The fake never brings a failed create back itself.
func recoversLater(t *testing.T, c *cliRun, object string) (recovers func()) {
	t.Helper()
	var active atomic.Bool
	proxyCluster(t, c, func(resp *http.Response) error {
		return editClusterRead(resp, object, func(row map[string]any) int {
			if active.Load() && row["state"] == "failed" {
				row["state"] = "active"
				delete(row, "stateReason")
				delete(row, "stateMessage")
				if operation, ok := row["operation"].(map[string]any); ok {
					operation["status"] = "succeeded"
					delete(operation, "error")
				}
			}
			return http.StatusOK
		})
	})
	return func() { active.Store(true) }
}

// failsToCreate applies a create that the platform fails, and returns the
// object's UID.
func failsToCreate(t *testing.T, c *cliRun, k taintedKind) string {
	t.Helper()
	c.write(k.config)
	if out, ok := c.run("apply", "-auto-approve"); ok {
		t.Fatalf("the create didn't fail:\n%s", out)
	}
	return fakeUID(t, k.path)
}

// failingKinds runs a case for the kinds whose create the fake can fail.
func failingKinds(t *testing.T, p string, run func(*testing.T, *cliRun, taintedKind)) {
	t.Helper()
	fakeOnly(t, "it fails creates and edits the reads after them")
	eachTaintedKind(t, p, onlyKinds(clusterType, instanceGroupType), func(t *testing.T, c *cliRun, k taintedKind) {
		k.config = strings.Replace(k.config, `"plain"`, `"`+createFails+`"`, 1)
		run(t, c, k)
	})
}

// A saved plan replaces a tainted object because its create failed. The object
// recovers before the apply, which then has to leave it alone. A new plan or a
// destroy, made with the object as it is now, still deletes it.
func TestAccTaintedReplacement_LeavesAFailedCreateThatRecovered(t *testing.T) {
	t.Parallel()
	for _, next := range []string{"apply", "destroy", "destroy -refresh=false"} {
		name := strings.ReplaceAll(next, " -refresh=false", "-saved-state")
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			failingKinds(t, "acc-tf-"+name, func(t *testing.T, c *cliRun, k taintedKind) {
				recovers := recoversLater(t, c, k.path)
				uid := failsToCreate(t, c, k)
				c.step("plan the replacement", 0, "1 to add, 0 to change, 1 to destroy", "plan", "-out=saved.tfplan")
				recovers()
				c.leavesAfter(nil, k.path, 1, "changed since the plan", "apply", "saved.tfplan")
				c.requireRow(k.address(), uid, "after the refusal")
				deletes := countRequests(t, http.MethodDelete, k.path)
				args := strings.Fields(next)
				if args[0] == "apply" {
					plain := strings.Replace(k.config, createFails, "plain", 1)
					c.write(plain)
					if k.typ == clusterType {
						// The recovered cluster can be in use, so only `allow_replace` replaces it.
						c.leavesAfter(nil, k.path, 1, "This apply doesn't replace cluster", "apply", "-auto-approve")
						c.requireRow(k.address(), uid, "after the second refusal")
						c.write(strings.Replace(plain, "{\n", "{\n  allow_replace = true\n", 1))
					}
				}
				c.must(append(args, "-auto-approve")...)
				deletes(1)
				c.must("destroy", "-auto-approve")
			})
		})
	}
}
