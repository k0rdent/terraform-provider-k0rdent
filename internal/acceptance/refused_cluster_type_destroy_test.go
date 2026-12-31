package acceptance

import (
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

// The plan warns about a cluster type that can't back a new cluster. It must
// not refuse it, because `terraform destroy` plans the configuration first.
func TestAccCluster_RefusedClusterTypeWarnsAndLeavesDestroyWorking(t *testing.T) {
	fakeOnly(t, countsServed)
	t.Parallel()
	for name, ref := range map[string]string{
		"acc-type-missing":    clusterTypeRef + "-none",
		"acc-version-missing": clusterTypeRef + "/versions/99999999-9999-4999-8999-999999999999",
		"acc-version-retired": clusterTypeRef + "/versions/11111111-1111-1111-1111-111111111111",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newCLIRun(t)
			c.addEnv(testmatrix.RecordEnv, "")
			pool := `"` + accWorkerPool + `" = `
			group := strings.Replace(editedObject(instanceGroupType, name, clusterTypeRef, pool+"{ size = 1 }", ""), `"test"`, `"kept"`, 1)
			c.write(group)
			c.must("apply", "-auto-approve")
			destroyed := false
			t.Cleanup(func() {
				if !destroyed {
					c.write(group)
					c.must("destroy", "-auto-approve")
				}
			})

			c.write(group + editedObject(clusterType, name, ref, pool+"{ node_count = 1 }", ""))
			const summary = "The platform would refuse this cluster type"
			mustSay(t, "plan", c.must("plan", "-out=new.tfplan"), "Warning: "+summary, "`terraform destroy` isn't affected")
			out, code := c.runCode("apply", "new.tfplan")
			if code != 1 {
				t.Errorf("the apply exited %d, want 1:\n%s", code, out)
			}
			mustSay(t, "apply", out, "Error: Could not create the cluster")

			c.must("destroy", "-auto-approve")
			destroyed = true
			requireNoManagedState(t, c)
		})
	}
}
