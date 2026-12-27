package acceptance

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// The new ID of a replacement already belongs to another deployment's object, so
// the create can't work. Unless it goes first, Terraform would delete the running
// object for nothing. The apply has to end with both objects as they were and the
// row in state. The plan is no error, or it would stop `terraform destroy` too.
func TestAccReplacement_OntoATakenNameKeepsTheObject(t *testing.T) {
	fakeOnly(t, countsServed)
	t.Parallel()
	for _, createFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("create_before_destroy=%t", createFirst), func(t *testing.T) {
			t.Parallel()
			eachTagDriftKind(t, fmt.Sprintf("acc-onto-%t", createFirst), "", func(t *testing.T, c *cliRun, k tagDriftKind) {
				checkReplaceOntoTaken(t, c, k, createFirst)
			})
		})
	}
}

func checkReplaceOntoTaken(t *testing.T, c *cliRun, k tagDriftKind, createFirst bool) {
	t.Helper()
	settings := fmt.Sprintf("  lifecycle { create_before_destroy = %t }\n", createFirst)
	if k.typ != securityGroupType {
		settings += "  allow_replace = true\n"
	}
	theirID, theirPath := k.id+"-taken", k.path+"-taken"
	first := strings.Replace(k.config, `create = "1s"`, `create = "60s"`, 1)
	taken := strings.Replace(first, k.id, theirID, 1)
	config, onto := inLast(first, settings), inLast(taken, settings)
	other := newCLIRun(t)
	other.write(formatHCL(taken))
	other.must("apply", "-auto-approve")
	t.Cleanup(func() { other.must("destroy", "-auto-approve") })
	c.write(config)
	c.must("apply", "-auto-approve")

	uid, before := fakeUID(t, k.path), platformRow(t, k.path)
	unchanged := clusterWrites(t, k.path)
	c.write(onto)
	c.step("plan the replacement", 0, "1 to add, 0 to change, 1 to destroy", "plan")
	c.leaves(theirPath, 1, theirID, "apply", "-auto-approve")
	unchanged("the refused replacement")
	if held := c.heldUID(k.address()); held != uid {
		t.Errorf("state holds uid %q after the refused replacement, want %q", held, uid)
	}
	if after := platformRow(t, k.path); !reflect.DeepEqual(after, before) {
		t.Errorf("the refused replacement changed the row's object from %v to %v", before, after)
	}
	c.write(config)
	c.step("plan with the ID set back", 0, "No changes", "plan", "-detailed-exitcode")

	c.write(onto)
	c.leaves(theirPath, 0, "1 destroyed", "destroy", "-auto-approve")
	awaitFakeGone(t, k.path)
	requireNoManagedState(t, c)
}
