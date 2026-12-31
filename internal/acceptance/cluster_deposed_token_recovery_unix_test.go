//go:build unix

package acceptance

import (
	"fmt"
	"net/http"
	"path"
	"strings"
	"testing"
)

func TestAccCluster_RecoversDeposedDeleteAfterKilledTokenChange(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it kills the run after the fake accepts the tag write")
	const old = "acc-deposed-killed-token"
	oldAddr := clusterType + ".old"
	next, other := old+"-new", old+"-other"
	object := clusterAPIPath(old)
	change := beforeTokenChange()
	change.token = laterToken
	c := killedAtToken(t, old, change)
	c.destroyOnCleanup()
	uid := fakeUID(t, object)

	replacement := strings.Replace(change.config(old), fmt.Sprintf("= %q", old), fmt.Sprintf("= %q", next), 1)
	replacement = inLast(replacement, replacesLast+"  depends_on = ["+clusterType+".other]\n")
	otherCluster := strings.Replace(retagged("").config(other), clusterType+"\" \"test\"", clusterType+"\" \"other\"", 1)
	otherCluster = strings.Replace(otherCluster, securityGroupType+"\" \"a\"", securityGroupType+"\" \"other\"", 1)
	config := replacement + otherCluster
	c.write(config)
	c.must("taint", clusterAddr)
	post := http.MethodPost + " " + path.Dir(object)
	c.leavesAfter([]string{post, post}, object, 1, "the old cluster carries another create token", "apply", "-auto-approve", "-refresh=false")
	if rows := c.rowsAt(clusterAddr); len(rows) != 2 || rows[1].uid != uid || !rows[1].deposed {
		t.Fatalf("the original cluster was not kept for retry: %v", rows)
	}
	c.leaves(object, 1, "the old cluster carries another create token", "apply", "-auto-approve")
	destroy := c.must("plan", "-destroy", "-refresh=false")
	mustSay(t, "destroy advice", destroy, "deposed object", "To delete the old cluster, import it at a separate address",
		"`terraform plan -destroy -target='<old address>'`", "`terraform destroy -target='<old address>'`",
		"Remove the temporary resource block after the targeted destroy.")

	oldBlock := strings.Replace(change.config(old), clusterType+"\" \"test\"", clusterType+"\" \"old\"", 1)
	oldBlock = strings.Replace(oldBlock, securityGroupType+"\" \"a\"", securityGroupType+"\" \"old\"", 1)
	oldBlock = oldBlock[strings.Index(oldBlock, "resource \""+clusterType+"\""):]
	c.write(config + oldBlock)
	c.must("state", "rm", clusterAddr)
	c.must("import", clusterAddr, next)
	c.must("import", oldAddr, old)
	if got := c.holds(oldAddr, object); got != uid {
		t.Fatalf("the recovery imported UID %q, want %q", got, uid)
	}
	nextUID, otherUID := c.holds(clusterAddr, clusterAPIPath(next)), c.holds(clusterType+".other", clusterAPIPath(other))
	target := "-target=" + oldAddr
	mustSay(t, "targeted destroy plan", c.must("plan", "-destroy", target), oldAddr+" will be destroyed", "0 to add, 0 to change, 1 to destroy")
	c.deletesOnce(object, target)
	c.write(config)
	unsent := c.sendsNothingTo(object)
	out, code := c.runCode("apply", "-auto-approve")
	unsent("apply after removing the temporary block")
	if code != 0 {
		t.Fatalf("apply after removing the temporary block exited %d:\n%s", code, out)
	}
	awaitFakeGone(t, object)
	if got := c.holds(clusterAddr, clusterAPIPath(next)); got != nextUID {
		t.Errorf("the replacement UID is %q, want %q", got, nextUID)
	}
	if got := c.holds(clusterType+".other", clusterAPIPath(other)); got != otherUID {
		t.Errorf("the unrelated cluster UID is %q, want %q", got, otherUID)
	}
}
