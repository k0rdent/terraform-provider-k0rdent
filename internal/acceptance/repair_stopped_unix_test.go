//go:build unix

package acceptance

import (
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// A group change failed, and state has no record of it. The configuration
// stays as it was, so the plan and the apply have to name the request that
// finishes the change, before they say how to replace the cluster.
func TestAccRepairGuard_SameConfigurationWithoutARecord(t *testing.T) {
	t.Parallel()
	fakeOnly(t, markerOnly)
	for _, lost := range []string{"import", "killed"} {
		t.Run(lost, func(t *testing.T) {
			t.Parallel()
			name := "rg-same-" + lost
			path := clusterAPIPath(name)
			var c *cliRun
			if lost == "import" {
				c = brokenCluster(t, name)
				c.must("state", "rm", clusterType+".test")
				c.must("import", clusterType+".test", name)
			} else {
				c = killedChange(t, name, markedCluster(name, "[]", ""), markedCluster(name, groupsBA, ""))
				untilState(t, path, "failed")
			}
			body := fmt.Sprintf(`{"securityGroups": [%q, %q]}`, markedGroup(name), name+"-sg-a")
			for _, command := range [][]string{{"plan"}, {"apply", "-auto-approve"}} {
				out, _ := c.runCode(command...)
				says := strings.Join(strings.Fields(strings.ReplaceAll(out, "│", "")), " ")
				if command[0] == "apply" {
					// Its plan's warning comes first and gives the request too.
					_, says, _ = strings.Cut(says, "Error:")
				}
				request, replace := strings.Index(says, "PATCH "+path+" with the body "+body), strings.Index(says, "-replace=")
				if request < 0 || replace >= 0 && replace < request {
					t.Errorf("%v names the request at %d and the replacement at %d:\n%s", command, request, replace, out)
				}
			}
			if got := rowOf(t, path).State; got != "failed" {
				t.Fatalf("the cluster reads %s", got)
			}
			mustSend(t, http.MethodPatch, path, body)
			untilState(t, path, "active")
			c.step("apply", 0, "", "apply", "-auto-approve")
			c.step("plan after it", 0, "No changes", "plan", "-detailed-exitcode")
			c.must("destroy", "-auto-approve")
		})
	}
}

// TestAccRepairGuard_NoGroupsNoGroupAdvice checks that the error doesn't
// recommend retrying a group change for a cluster without groups. That request
// could make the platform report an incompletely created cluster as active.
func TestAccRepairGuard_NoGroupsNoGroupAdvice(t *testing.T) {
	t.Parallel()
	fakeOnly(t, markerOnly)
	const name = "rg-no-groups"
	c := newCLIRun(t)
	failedWithoutProof(t, c, name, createFails)
	c.write(importedFailed(name, createFails, ""))
	c.must("import", clusterType+".test", name)
	if out, _ := c.runCode("apply", "-auto-approve"); strings.Contains(out, "securityGroups") || !strings.Contains(out, "is still failed") {
		t.Errorf("the apply says:\n%s", out)
	}
	c.must("destroy", "-auto-approve")
}

// TestAccRepairGuard_NothingToFinishWithoutARecord checks an unchanged group
// list without a failure record. If the cluster is kept as failed or the change
// was cancelled, the provider warns without resending the list. A changed list
// still triggers a request.
func TestAccRepairGuard_NothingToFinishWithoutARecord(t *testing.T) {
	t.Parallel()
	fakeOnly(t, markerOnly)
	for _, how := range []string{"keep", "cancelled"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			name, extra := "rg-nothing-"+how, ""
			if how == "keep" {
				extra = "  on_failed = \"keep\"\n"
			}
			c := brokenCluster(t, name)
			c.must("state", "rm", clusterType+".test")
			c.must("import", clusterType+".test", name)
			if how == "cancelled" {
				proxyClusterRequests(t, c, func(resp *http.Response) error {
					return editClusterRead(resp, clusterAPIPath(name), func(row map[string]any) int {
						row["stateReason"] = "CANCELLED"
						setOperation(row, "status", "cancelled")
						return http.StatusOK
					})
				}, nil)
			}
			c.write(markedCluster(name, groupsBA, extra))
			if out, code := c.runCode("apply", "-auto-approve"); code != 0 || strings.Contains(out, "PATCH") || !strings.Contains(out, "failed") {
				t.Errorf("the unchanged list exited %d:\n%s", code, out)
			}
			c.write(markedCluster(name, onlyGroupA(), extra))
			c.step("a changed list", 1, "PATCH "+clusterAPIPath(name), "apply", "-auto-approve")
			destroyUnreferenced(c)
		})
	}
}

// TestAccRepairGuard_CancelDuringAnOutage cancels the run after the platform
// accepts a group change and stops responding. Apply must exit before the
// runner kills it.
func TestAccRepairGuard_CancelDuringAnOutage(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it hangs the platform")
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		for _, answered := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/answered=%t", sig, answered), func(t *testing.T) {
				t.Parallel()
				name := fmt.Sprintf("rg-hang-%d-%t", int(sig), answered)
				path := clusterAPIPath(name)
				release, hung := make(chan struct{}), make(chan struct{}, 99)
				var armed, out atomic.Bool
				c := newCLIRun(t)
				proxyClusterRequests(t, c, func(resp *http.Response) error {
					if armed.Load() && resp.Request.Method == http.MethodPatch && resp.Request.URL.Path == path {
						out.Store(true)
						if answered {
							// The change gets an error, and the read after it hangs.
							return rewriteResponse(resp, http.StatusBadGateway, map[string]any{})
						}
					}
					if out.Load() {
						hung <- struct{}{}
						<-release
					}
					return nil
				}, nil)
				c.write(markedCluster(name, "[]", ""))
				c.must("apply", "-auto-approve")
				c.write(markedCluster(name, onlyGroupA(), ""))
				armed.Store(true)
				p := interruptedPost{c: c}
				p.start(t)
				select {
				case <-hung:
				case out := <-p.done:
					t.Fatalf("the apply ended before the platform hung:\n%s", out)
				case <-time.After(time.Minute):
					t.Fatal("the change was never sent")
				}
				p.signal(sig)
				if !p.stopsWithin(12 * time.Second) {
					t.Error("the apply still ran 12 seconds after it was cancelled")
				}
				close(release)
				<-p.done
				armed.Store(false)
				out.Store(false)
				untilState(t, path, "active")
				c.step("apply again", 0, "", "apply", "-auto-approve")
				c.step("plan after it", 0, "No changes", "plan", "-detailed-exitcode")
				c.must("destroy", "-auto-approve")
			})
		}
	}
}
