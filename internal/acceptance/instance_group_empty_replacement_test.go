package acceptance

import (
	"fmt"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

func TestAccInstanceGroup_ReplacementRequiresAPool(t *testing.T) {
	fakeOnly(t, "uses the fake ClusterType catalog")
	t.Parallel()
	for _, mode := range []string{"rename", "forced", "tainted"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			checkGroupReplacementWithoutPools(t, mode)
		})
	}
}

func checkGroupReplacementWithoutPools(t *testing.T, mode string) {
	t.Helper()
	c := newCLIRun(t)
	c.addEnv(testmatrix.RecordEnv, "")
	name := "acc-empty-pools-" + mode
	initial := poolBoundsConfig(instanceGroupType, name, clusterTypeRef, accWorkerPool+" = { size = 2 }")
	c.write(initial)
	c.must("apply", "-auto-approve")
	t.Cleanup(func() {
		c.write(initial)
		c.must("destroy", "-auto-approve")
	})
	before := c.rowsAt(instanceGroupAddr)
	plan := []string{"plan", "-out=replace.tfplan"}
	apply := []string{"apply", "-auto-approve"}
	next := name
	switch mode {
	case "rename":
		next += "-new"
	case "forced":
		plan = append(plan, "-replace="+instanceGroupAddr)
		apply = append(apply, "-replace="+instanceGroupAddr)
	case "tainted":
		c.must("taint", instanceGroupAddr)
		before = c.rowsAt(instanceGroupAddr)
	}
	c.write(fmt.Sprintf(`
resource %q "test" {
  id            = %q
  cluster_type  = %q
  allow_replace = true
}
`, instanceGroupType, next, clusterTypeRef))
	checkEmptyGroupReplacement(t, c, name, mode, plan, apply)
	// Core can drop private data when it retries the delete of a tainted row.
	if after := c.rowsAt(instanceGroupAddr); len(before) != 1 || len(after) != 1 ||
		after[0].uid != before[0].uid || after[0].tainted != before[0].tainted || after[0].deposed {
		t.Fatalf("refused replacement left %v, want the original row %v", after, before)
	}
	requirePoolPlanExit(t, c, 2, "-destroy")
	c.must("destroy", "-auto-approve")
	requireNoManagedState(t, c)
}

func checkEmptyGroupReplacement(t *testing.T, c *cliRun, name, mode string, plan, apply []string) {
	t.Helper()
	const summary = "An instance group needs at least one node pool"
	untouched := c.sendsNothingTo(poolComputeCollection("instance-groups") + "/" + name)
	defer untouched("the refused replacement")
	out := c.must(plan...)
	// Core can discard the second plan's warnings for an explicit -replace.
	if mode != "forced" {
		mustSay(t, "replacement plan", out, "Warning: "+summary)
	}
	c.step("apply a saved replacement without pools", 1, "Error: "+summary, "apply", "replace.tfplan")
	c.step("apply a replacement without pools", 1, "Error: "+summary, apply...)
}
