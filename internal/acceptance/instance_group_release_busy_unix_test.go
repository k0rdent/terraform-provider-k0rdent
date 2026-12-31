//go:build unix

package acceptance

import (
	"fmt"
	"net/http"
	"path"
	"strings"
	"sync/atomic"
	"testing"
)

// A group is replaced by taking over another one and releasing an idle host of
// it. If the host has started to run since the plan, the takeover can't shrink
// that group, so the apply has to keep the old one.
func TestAccInstanceGroup_ReplacementKeepsTheGroupIfTheReleasedHostRuns(t *testing.T) {
	t.Parallel()
	for _, next := range []string{"apply", "destroy", "destroy -refresh=false"} {
		name := "acc-ig-busy-" + strings.ReplaceAll(next, " -refresh=", "-")
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			taken, workers := newReleaseRun(t, name+"-taken")
			taken.deprovision(workers[1])
			uid := fakeUID(t, taken.path)

			c := newCLIRun(t)
			var runs atomic.Bool
			list := path.Dir(path.Dir(taken.path)) + "/instances"
			proxyCluster(t, c, func(resp *http.Response) error {
				return editClusterRead(resp, list, func(page map[string]any) int {
					hosts, listed := page["instances"].([]any)
					if !listed {
						return http.StatusOK
					}
					for _, row := range hosts {
						if host, ok := row.(map[string]any); ok && runs.Load() && host["id"] == workers[1] {
							host["state"] = "active"
						}
					}
					return http.StatusOK
				})
			})
			group := func(id string, size int, more string) string {
				return formatHCL(fmt.Sprintf(`
resource %q "test" {
  id            = %q
  cluster_type  = %q
  allow_replace = true
  node_pool     = { %q = { size = %d } }
%s}
`, instanceGroupType, id, clusterTypeRef, accWorkerPool, size, more))
			}
			own := path.Dir(taken.path) + "/" + name
			c.write(group(name, 1, ""))
			c.must("apply", "-auto-approve")
			owned := fakeUID(t, own)
			c.write(group(name+"-taken", 2, fmt.Sprintf("  adopt_uid = %q\n  release_instances = { %q = [%q] }\n", uid, accWorkerPool, workers[1])))
			c.must("plan", "-out=saved.tfplan")

			runs.Store(true)
			c.leavesAfter(nil, own, 1, "Could not shrink the instance group", "apply", "saved.tfplan")
			c.requireRow(instanceGroupType+".test", owned, "after the refusal")
			if after := taken.workers(); len(after) != len(workers) {
				t.Errorf("the other group went from hosts %v to %v", workers, after)
			}
			if next != "apply" {
				c.deletesOnce(own, strings.Fields(next)[1:]...)
				return
			}
			runs.Store(false)
			c.must("apply", "-auto-approve")
			if got := c.heldUID(instanceGroupType + ".test"); got != uid {
				t.Errorf("the row holds %s after the takeover, want %s", got, uid)
			}
			if after := taken.workers(); len(after) != len(workers)-1 {
				t.Errorf("the group holds %v, want every host but %s", after, workers[1])
			}
			c.must("destroy", "-auto-approve")
		})
	}
}
