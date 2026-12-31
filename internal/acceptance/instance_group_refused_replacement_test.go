package acceptance

import (
	"fmt"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

func TestAccInstanceGroup_RefusedReplacementKeepsRowAndAllowsDestroy(t *testing.T) {
	fakeOnly(t, countsServed)
	t.Parallel()
	for _, condition := range []string{"tainted", "failed"} {
		t.Run(condition, func(t *testing.T) {
			t.Parallel()
			checkRefusedGroupReplacement(t, condition)
		})
	}
}

func checkRefusedGroupReplacement(t *testing.T, condition string) {
	t.Helper()
	c := newCLIRun(t)
	c.addEnv(testmatrix.RecordEnv, "")
	name := "acc-refused-group-" + condition
	address := instanceGroupType + ".test"
	ref := boundsVersion("gpu-poolgrow", "eeeeeeee", 1)
	display := "acceptance"
	if condition == "failed" {
		display = createFails
	}
	config := func(size int) string {
		return editedObject(instanceGroupType, name, ref, fmt.Sprintf("workers = { size = %d }", size),
			fmt.Sprintf("display_name = %q\n  on_create_timeout = \"keep\"", display))
	}
	c.write(config(2))
	out, code := c.runCode("apply", "-auto-approve")
	if condition == "tainted" {
		if code != 0 {
			t.Fatalf("create exited %d:\n%s", code, out)
		}
		c.must("taint", address)
	} else {
		if code != 1 {
			t.Fatalf("failed create exited %d:\n%s", code, out)
		}
		c.must("untaint", address)
	}
	t.Cleanup(func() {
		c.write(config(2))
		c.must("destroy", "-auto-approve")
	})
	before := c.rowsAt(address)
	if len(before) != 1 {
		t.Fatalf("initial apply left %v:\n%s", before, out)
	}
	c.write(config(20))
	c.must("plan", "-out=edit.tfplan")
	requirePoolPlanExit(t, c, 2, "-destroy")
	untouched := c.sendsNothingTo(poolComputeCollection("instance-groups") + "/" + name)
	out, code = c.runCode("apply", "edit.tfplan")
	if rows := c.rowsAt(address); code != 1 || len(rows) != 1 || rows[0].uid != before[0].uid || rows[0].tainted != before[0].tainted || rows[0].deposed {
		t.Errorf("apply exited %d, left %v after %v, want exit 1 and the same row:\n%s", code, rows, before, out)
	}
	mustSay(t, "apply", out, "Error: "+poolBoundsSummary)
	untouched("the refused replacement")
	requirePoolPlanExit(t, c, 2, "-destroy")
	c.must("destroy", "-auto-approve")
	requireNoManagedState(t, c)
}
