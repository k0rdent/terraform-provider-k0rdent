//go:build unix

package acceptance

import (
	"fmt"
	"testing"
)

// TestAccSecurityGroup_RepairsAnImportedFailedGroup imports a group whose create
// failed. The next apply sends the rules again, and that repairs the group.
func TestAccSecurityGroup_RepairsAnImportedFailedGroup(t *testing.T) {
	fakeOnly(t, "it makes a create fail in the fake")
	t.Parallel()
	c := newCLIRun(t)
	const id = "acc-imported-failed-group"
	group := func(label, id, display string) string {
		return fmt.Sprintf("resource %q %q {\n  id = %q\n  display_name = %q\n  ingress {\n    name = \"ssh\"\n    action = \"permit\"\n"+
			"    protocol = \"tcp\"\n    source_prefix = \"10.0.0.0/8\"\n    destination_prefix = \"0.0.0.0/0\"\n    destination_port_range = \"22\"\n  }\n}\n",
			securityGroupType, label, id, display)
	}
	object := generatedProjectPath + accProject + "/networking/security-groups/" + id
	address := securityGroupType + ".test"
	beside := group("beside", id+"-beside", "beside")
	writeAliased(c, beside)
	c.must("apply", "-auto-approve")

	writeAliased(c, beside, group("test", id, settlesFailed))
	if out, code := c.runCode("apply", "-auto-approve"); code != 1 {
		t.Fatalf("the create exited %d, want a failed group:\n%s", code, out)
	}
	uid := fakeUID(t, object)
	c.must("state", "rm", address)
	c.must("import", address, id)

	// Review the import with a saved plan before allowing a write.
	unchanged := c.sendsNothingTo(object)
	c.must("plan", "-out=import-review.tfplan")
	mustSay(t, "first plan after import", c.must("show", "import-review.tfplan"), "will be updated in-place")
	unchanged("plan and show")
	untouched := c.sendsNothingTo(object + "-beside")
	c.must("apply", "import-review.tfplan")
	c.must("plan", "-detailed-exitcode")
	if row := platformRow(t, object); row["state"] != "active" || row["uid"] != uid {
		t.Errorf("the group is %v with the UID %v, want active and %s", row["state"], row["uid"], uid)
	}
	untouched("the repair")
	c.must("destroy", "-auto-approve")
	requireNoManagedState(t, c)
}
