//go:build unix

package acceptance

import (
	"context"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
)

// The pipeline is cancelled before the platform answers a security group
// change, and the platform then takes longer to answer a read than a cancelled
// run may wait. The change is accepted and fails. The next apply has to repair
// it without replacing the cluster.
func TestAccCancel_GroupChangeWithSlowReads(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it slows the platform down")
	for _, next := range []string{"apply", "apply without a refresh", "destroy", "group removed"} {
		t.Run(next, func(t *testing.T) {
			t.Parallel()
			tag := strings.ReplaceAll(next, " ", "-")
			id, other := "slow-gr-"+tag, "slow-gr-other-"+tag
			beside := formatted(rewriteResourceNames(markedCluster(other, "[]", "")))
			tc := cancelCase{
				path:   clusterAPIPath(id),
				before: markedCluster(id, "[]", "") + beside,
				after:  markedCluster(id, "["+securityGroupType+".b.id]", "") + beside,
			}
			c := newCLIRun(t)
			p := &stoppingPlatform{starts: aWrite, holdFirst: true, slow: 4 * time.Second}
			took, out := cancelWhileStopped(t, c, p, tc, syscall.SIGINT, cancelLimit)
			t.Logf("stopped after %s", took)
			before, untouched := fakeUID(t, clusterAPIPath(id)), fakeUID(t, clusterAPIPath(other))
			waitForRowState(t, clusterAPIPath(id), "failed")
			switch next {
			case "apply":
				c.step("plan after the failure", 2, repairPlanned, "plan", "-detailed-exitcode")
				c.step("apply again", 0, "", "apply", "-auto-approve")
			case "apply without a refresh":
				c.run("apply", "-auto-approve", "-refresh=false")
				c.step("apply again", 0, "", "apply", "-auto-approve")
			case "group removed":
				c.write(formatted(tc.before))
				c.step("apply without the group", 0, "", "apply", "-auto-approve")
			}
			if next != "destroy" {
				c.step("plan after the repair", 0, "No changes", "plan", "-detailed-exitcode")
				if got := fakeUID(t, clusterAPIPath(id)); got != before {
					t.Errorf("the cluster was replaced: %s, then %s", before, got)
				}
				if got := fakeUID(t, clusterAPIPath(other)); got != untouched {
					t.Errorf("the other cluster was replaced:\n%s", out)
				}
			}
			c.step("destroy", 0, "", "destroy", "-auto-approve")
		})
	}
}

// rewriteResourceNames gives a second copy of a configuration its own
// addresses.
func rewriteResourceNames(config string) string {
	for _, name := range []string{"test", "a", "b"} {
		config = strings.ReplaceAll(config, `" "`+name+`"`, `" "other_`+name+`"`)
	}
	return config
}

func waitForRowState(t *testing.T, path, want string) {
	t.Helper()
	last := ""
	if !testwait.Within(t.Context(), 12*time.Second, 200*time.Millisecond, func(context.Context) bool {
		var row struct {
			State string `json:"state"`
		}
		readFakeJSON(t, path, &row)
		last = row.State
		return last == want
	}) {
		t.Fatalf("%s is %q, want %q", path, last, want)
	}
}
