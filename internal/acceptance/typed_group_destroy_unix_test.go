//go:build unix

package acceptance

import (
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

// A security group that the cluster names by a typed ID can be deleted first. The
// platform refuses that until the cluster is gone.
func TestAccSecurityGroup_IsDeletedAfterItsClusterWithoutAnOrder(t *testing.T) {
	fakeOnly(t, "it delays requests through a proxy")
	t.Parallel()
	const name = "acc-typed-destroy"
	scope := "/v1/regions/" + accRegion + "/projects/" + accProject
	c := newCLIRun(t)
	kept := typedGroup("kept", name+"-kept", "")
	c.write(kept + typedGroup("held", name, ""))
	c.destroyOnCleanup()
	c.must("apply", "-auto-approve")
	c.write(kept + typedGroup("held", name, "") + replaceableCluster(name, "  security_groups = [\""+name+"\"]\n"))
	c.must("apply", "-auto-approve")
	keptUID, clusterUID := c.heldUID(securityGroupType+".kept"), c.heldUID(clusterAddr)

	var refused, clusterDeletes atomic.Int64
	proxyClusterRequests(t, c, func(resp *http.Response) error {
		if resp.Request.Method == http.MethodDelete && resp.StatusCode == http.StatusConflict {
			refused.Add(1)
		}
		return nil
	}, func(_ http.ResponseWriter, req *http.Request) bool {
		if req.Method == http.MethodDelete && req.URL.Path == scope+"/compute/clusters/"+name {
			clusterDeletes.Add(1)
			holdUntil(t, req, "the group's delete was never refused", func() bool { return refused.Load() > 0 })
		}
		return false
	})

	// The cluster stays, so the refusal stands and comes soon.
	start := time.Now()
	out, code := c.runCode("destroy", "-auto-approve", "-target="+securityGroupType+".held")
	if took := time.Since(start); code != 1 || took > 30*time.Second || clusterDeletes.Load() != 0 {
		t.Fatalf("destroy of the group alone exited %d after %s and sent %d deletes for the cluster:\n%s", code, took, clusterDeletes.Load(), out)
	}
	mustSay(t, "destroy", out, "is attached to: cluster "+name, "What is holding this security group")
	if got := c.heldUID(clusterAddr); got != clusterUID {
		t.Fatalf("the cluster has UID %q, want %q", got, clusterUID)
	}

	refused.Store(0)
	c.write(kept)
	c.must("apply", "-auto-approve")
	c.step("plan after the apply", 0, "No changes", "plan", "-detailed-exitcode")
	if got := c.heldUID(securityGroupType + ".kept"); got != keptUID {
		t.Errorf("the other group has UID %q, want %q", got, keptUID)
	}
	c.must("destroy", "-auto-approve")
	requireNoManagedState(t, c)
}
