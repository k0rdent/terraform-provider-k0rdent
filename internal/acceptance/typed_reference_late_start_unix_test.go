//go:build unix

package acceptance

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// A literal ID gives the cluster's delete no dependency on the group's create.
// Hold the group's prerequisite until the delete check finishes to show what
// happens when Terraform can't start the group's create during that check.
func TestAccReplacement_ATypedGroupStartsAfterDeleteCheck(t *testing.T) {
	fakeOnly(t, "it controls request order through a proxy")
	t.Parallel()
	const name = "acc-typed-late-start"
	cluster := clusterCollection + "/" + name + "-old"
	groups := "/v1/regions/" + accRegion + "/projects/" + accProject + "/networking/security-groups"
	group := groups + "/" + name + "-new"
	kept := groups + "/" + name + "-kept"
	created := securityGroupType + ".new"

	c := newCLIRun(t)
	var applying atomic.Bool
	var looks, deletes, posts atomic.Int64
	var order planOrder
	trace := filepath.Join(t.TempDir(), "apply.log")
	done := `vertex "` + clusterAddr + ` (destroy)": visit complete`
	proxyClusterRequests(t, c, nil, func(_ http.ResponseWriter, req *http.Request) bool {
		order.holds(t, req)
		if !applying.Load() {
			return false
		}
		switch {
		case req.Method == http.MethodPatch && req.URL.Path == kept:
			holdUntil(t, req, "the cluster delete did not finish its check", func() bool {
				log, err := os.ReadFile(trace)
				return err == nil && strings.Contains(string(log), done)
			})
		case req.Method == http.MethodGet && req.URL.Path == group:
			looks.Add(1)
		case req.Method == http.MethodDelete && req.URL.Path == cluster:
			deletes.Add(1)
		case req.Method == http.MethodPost && req.URL.Path == groups:
			posts.Add(1)
		}
		return false
	})
	c.write(typedGroup("kept", name+"-kept", "") + replaceableCluster(name+"-old", ""))
	c.destroyOnCleanup()
	c.must("apply", "-auto-approve")
	uid := c.heldUID(clusterAddr)
	c.write(typedGroup("kept", name+"-kept", "  description = \"updated\"\n") +
		replaceableCluster(name+"-new", "  security_groups = [\""+name+"-new\"]\n") +
		typedGroup("new", name+"-new", "  depends_on = ["+securityGroupType+".kept]\n"))
	if out, code := order.plan(c, kept, []string{clusterAddr}, "-out=tfplan"); code != 0 {
		t.Fatalf("plan exited %d:\n%s", code, out)
	}
	c.addEnv("TF_LOG_CORE", "TRACE")
	c.addEnv("TF_LOG_PATH", trace)
	applying.Store(true)
	out, code := c.runCode("apply", "tfplan")
	applying.Store(false)
	c.addEnv("TF_LOG_CORE", "")
	c.addEnv("TF_LOG_PATH", "")
	if code != 1 || looks.Load() == 0 || deletes.Load() != 0 {
		t.Fatalf("apply exited %d after %d group reads and %d cluster deletes:\n%s", code, looks.Load(), deletes.Load(), out)
	}
	mustSay(t, "apply", out, "Destination security group not found", "row stays in state")
	if got := c.heldUID(clusterAddr); got != uid {
		t.Fatalf("the cluster has UID %q after the refused delete, want %q", got, uid)
	}
	if posts.Load() != 1 || c.heldUID(created) == "" {
		t.Fatalf("apply sent %d group creates, want one with a group in state", posts.Load())
	}
	checkTypedGroupApplyOrder(t, trace, done, created)
	t.Logf("apply exited %d after %d group reads, %d cluster deletes and %d group creates", code, looks.Load(), deletes.Load(), posts.Load())
	c.must("apply", "-auto-approve")
	c.step("plan after the apply", 0, "No changes", "plan", "-detailed-exitcode")
	c.must("destroy", "-auto-approve", "-target="+clusterAddr)
	c.must("destroy", "-auto-approve")
	requireNoManagedState(t, c)
}

func checkTypedGroupApplyOrder(t *testing.T, trace, done, created string) {
	t.Helper()
	log, err := os.ReadFile(trace)
	if err != nil {
		t.Fatal(err)
	}
	started := `vertex "` + created + `": starting visit`
	finishedAt := strings.Index(string(log), done+", with errors")
	if finishedAt < 0 || strings.Index(string(log), started) <= finishedAt {
		t.Fatal("the apply trace does not show the refused delete before the group started")
	}
	for _, line := range strings.Split(string(log), "\n") {
		if strings.Contains(line, done) || strings.Contains(line, started) {
			t.Log(line)
		}
	}
}
