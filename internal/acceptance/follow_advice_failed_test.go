package acceptance

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

// keptFailedCluster applies the last step of a text about a failed cluster. The
// plan mustn't replace it, the apply mustn't send anything, and the plan after
// that has to be empty.
func keptFailedCluster(t *testing.T, c *cliRun, address, path, uid string) {
	t.Helper()
	noWrites := clusterWrites(t, path)
	out := c.must("plan")
	mustNotSay(t, "the plan of a kept cluster", out, "must be replaced", "will be destroyed", "will be created")
	c.must("apply", "-auto-approve")
	noWrites("keeping the failed cluster")
	if live := fakeUID(t, path); live != uid {
		t.Fatalf("the cluster has UID %s, want %s", live, uid)
	}
	mustSay(t, "the plan after that", c.must("plan"), "No changes.")
	if rows := c.rowsAt(address); len(rows) != 1 || rows[0].tainted || rows[0].uid != uid {
		t.Errorf("state holds %+v, want one row that isn't tainted with UID %s", rows, uid)
	}
}

// destroysBoth ends a run with the failed cluster and the one beside it, which
// has to be the same one until then.
func destroysBoth(t *testing.T, c *cliRun, path, beside, uid string) {
	t.Helper()
	if live := fakeUID(t, beside); live != uid {
		t.Errorf("the cluster beside it has UID %s, want %s", live, uid)
	}
	c.must("destroy", "-auto-approve")
	for _, p := range []string{path, beside} {
		if status, _, err := readFake(p); err != nil || status != 404 {
			t.Errorf("%s answers %d %v after the destroy, want 404", p, status, err)
		}
	}
}

func besideFailed(name string) string {
	return strings.Replace(importedFailed(name, "beside", ""), `"test" {`, `"beside" {`, 1)
}

// TestAccAdviceFailed_Untaint has a failed create that the user untaints without
// `on_failed`. Its first plan can come before the failure is final. That plan
// shows no replacement, but the one that `terraform apply` makes can. The failed
// apply waits until the failure is final, so the first plan gets answers whose
// `Date` is from before that.
func TestAccAdviceFailed_Untaint(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it fails a create")
	for _, way := range []string{"follow", "saved", "guide"} {
		t.Run(way, func(t *testing.T) {
			t.Parallel()
			name := "acc-advice-failed-" + way
			path, beside := clusterCollection+"/"+name, clusterCollection+"/"+name+"-beside"
			c := newCLIRun(t)
			var clock atomic.Int64 // How far the platform's clock is off, in nanoseconds.
			proxyCluster(t, c, func(resp *http.Response) error {
				if off := clock.Load(); off != 0 {
					resp.Header.Set("Date", time.Now().Add(time.Duration(off)).UTC().Format(http.TimeFormat))
				}
				return nil
			})
			c.destroyOnCleanup()
			other := besideFailed(name + "-beside")
			c.write(other)
			c.must("apply", "-auto-approve")
			besideUID := fakeUID(t, beside)
			c.write(importedFailed(name, createFails, "") + other)
			if out, code := c.runCode("apply", "-auto-approve"); code == 0 {
				t.Fatalf("the create didn't fail:\n%s", out)
			}
			uid := fakeUID(t, path)

			if way == "guide" {
				// The steps in "Keep a failed cluster", in their order.
				c.write(importedFailed(name, createFails, keepFailed) + other)
				c.must("untaint", clusterAddr)
				keptFailedCluster(t, c, clusterAddr, path, uid)
				destroysBoth(t, c, path, beside, besideUID)
				return
			}

			c.must("untaint", clusterAddr)
			past := int64(provider.ProvisionalFailureWindow + 2*time.Second)
			clock.Store(-past)
			out := c.must("plan", "-out=first.tfplan")
			clock.Store(0)
			if strings.Contains(out, "must be replaced") {
				t.Fatalf("the first plan took the failure for final:\n%s", out)
			}
			said := strings.Join(strings.Fields(out), " ")
			if way == "follow" && strings.Contains(said, "that plan replaces the cluster, which deletes this one") {
				mustSay(t, "the first plan", out, "`on_failed = \"keep\"`", "That also keeps this cluster")
				c.write(importedFailed(name, createFails, keepFailed) + other)
				keptFailedCluster(t, c, clusterAddr, path, uid)
				destroysBoth(t, c, path, beside, besideUID)
				return
			}
			clock.Store(past) // The failure is final by now.
			args := []string{"apply", "-auto-approve"}
			if way == "saved" {
				args = []string{"apply", "first.tfplan"}
			}
			out, _ = c.runCode(args...)
			if live := fakeUID(t, path); live != uid {
				t.Fatalf("an apply after a plan without a replacement replaced the cluster:\n%s", out)
			}
			destroysBoth(t, c, path, beside, besideUID)
		})
	}
}
