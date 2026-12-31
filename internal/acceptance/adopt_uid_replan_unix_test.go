//go:build unix

package acceptance

import (
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
)

// The create at b names a's UID. Its ID and invalid worker count become known
// only during apply. Make the independent delete of a wait for b's plan error.
func TestAccAdoptUID_ARefusedReplanKeepsTheOldObject(t *testing.T) {
	fakeOnly(t, "it counts deletes at the fake")
	t.Parallel()
	k := adoptingKinds()[2]
	const id = "acc-uid-refused-replan"
	const refusal = "Node pool count is outside the ClusterType bounds"
	c := newCLIRun(t)
	c.write(k.block("a", id, "") + oldAddressWaits(k, 1))
	t.Cleanup(func() {
		c.write(k.block("a", id, ""))
		c.must("destroy", "-auto-approve", "-refresh=false")
	})
	c.must("apply", "-auto-approve")
	object := k.collection + "/" + id
	uid := c.holds(k.resource+".a", object)
	deletes := countRequests(t, http.MethodDelete, object)

	late := strings.Replace(k.block("b", id+"-wrong", "  "+adoptLine(uid)+"\n"),
		fmt.Sprintf("id = %q", id+"-wrong"), "id = terraform_data.late.output.id", 1)
	late = strings.Replace(late, "node_count = 2", "node_count = terraform_data.late.output.count", 1)
	late += fmt.Sprintf("resource \"terraform_data\" \"late\" {\n  input = { id = %q, count = 1000000 }\n}\n", id+"-wrong")
	// The destroy provisioner runs before a's delete. Terraform logs the error
	// from b's apply-time plan before the provisioner lets a's delete proceed.
	loggedRefusal := fmt.Sprintf(`vertex "%s.b" error: %s`, k.resource, refusal)
	wait := fmt.Sprintf("i=0; until grep -Fq '%s' apply.log; do sleep 0.1; i=$((i+1)); [ $i -lt 200 ] || exit 1; done", loggedRefusal)
	oldWaits := strings.Replace(oldAddressWaits(k, 0), fmt.Sprintf("%q", untilFile(claimStarted)), fmt.Sprintf("%q", wait), 1)
	c.write(k.block("a", id+"-new", "") + late + oldWaits)
	mustSay(t, "the plan", c.must("plan", "-out=saved.tfplan"), "The ID is known only at apply", "A pool count is known only at apply")
	c.addEnv("TF_LOG_CORE", "TRACE")
	c.addEnv("TF_LOG_PATH", filepath.Join(c.dir, "apply.log"))
	out, code := c.runCode("apply", "saved.tfplan")
	c.addEnv("TF_LOG_CORE", "")
	c.addEnv("TF_LOG_PATH", "")
	if code != 1 {
		t.Fatalf("the saved apply exited %d, want 1:\n%s", code, out)
	}
	mustSay(t, "the apply", out, refusal, "is moving to another address", "Nothing was deleted",
		"restore the old address's configuration and remove the new address", "run `terraform destroy`")
	deletes(0)
	c.requireRow(k.resource+".a", uid, "after the refused replan")
	if now := fakeUID(t, object); now != uid {
		t.Fatalf("the old cluster has UID %q, want %q", now, uid)
	}
	c.write(k.block("a", id, ""))
	c.must("destroy", "-auto-approve")
	deletes(1)
	requireNoManagedState(t, c)
}
