//go:build unix

package acceptance

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
)

var finishTeardown = regexp.MustCompile("`terraform (destroy -refresh=false)` finishes the teardown")

// A stopped destroy can leave a data source whose literal `id` names a VPC that
// is gone. The provider can't tell the plan of the next destroy from that of an
// apply with a wrong ID, so it refuses both. The command that the error names
// has to finish the destroy.
func TestAccVPC_LiteralReadAfterAStoppedDestroy(t *testing.T) {
	fakeOnly(t, "it removes a VPC through the fake's harness")
	t.Parallel()
	for _, owner := range []struct{ kind, short, collection string }{
		{clusterType, "cluster", clusterCollection},
		{instanceGroupType, "group", poolComputeCollection("instance-groups")},
	} {
		for _, serial := range []bool{false, true} {
			name := fmt.Sprintf("acc-literal-%s-%t", owner.short, serial)
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				other := newCLIRun(t)
				other.write(slowObject(owner.kind, name+"-other", "", "") + literalVPC(name+"-other"))
				other.must("apply", "-auto-approve", "-target="+owner.kind+".test")
				other.must("apply", "-auto-approve")
				t.Cleanup(func() { other.must("destroy", "-auto-approve") })

				c := newCLIRun(t)
				config := slowObject(owner.kind, name, deletesSlowly, `delete = "2m"`) + literalVPC(name)
				c.write(config)
				c.must("apply", "-auto-approve", "-target="+owner.kind+".test")
				c.must("apply", "-auto-approve")
				t.Cleanup(func() { c.run("destroy", "-auto-approve", "-refresh=false") })

				object := owner.collection + "/" + name
				interruptOwnerDestroy(t, c, object)
				dropFakeVPC(t, name)
				awaitFakeGone(t, object)
				if rows := c.must("state", "list"); !strings.Contains(rows, owner.kind+".test") {
					t.Fatalf("the stopped destroy left no row for its owner:\n%s", rows)
				}

				var order []string
				if serial {
					order = []string{"-parallelism=1"}
				}
				out, code := c.runCode(append([]string{"destroy", "-auto-approve"}, order...)...)
				if code != 1 {
					t.Fatalf("the destroy exited %d, want 1:\n%s", code, out)
				}
				mustSay(t, "the refused destroy", out, "Error: No such VPC")
				command := finishTeardown.FindStringSubmatch(strings.Join(strings.Fields(strings.ReplaceAll(out, "│", " ")), " "))
				if command == nil {
					t.Fatalf("the error names no command that finishes the destroy:\n%s", out)
				}
				// The owner is gone, so a write could only hit a later object of that name.
				sentNothing := c.sendsNothingTo(object)
				c.must(append(append(strings.Fields(command[1]), "-auto-approve"), order...)...)
				sentNothing("the destroy without a refresh")
				requireNoManagedState(t, c)
				if rows := strings.TrimSpace(c.must("state", "list")); rows != "" {
					t.Errorf("the destroy left rows:\n%s", rows)
				}
				if out, code := other.runCode("plan", "-detailed-exitcode"); code != 0 {
					t.Errorf("the plan of the other state exited %d, want 0:\n%s", code, out)
				}
			})
		}
	}
}

func literalVPC(owner string) string {
	return fmt.Sprintf("\ndata %q \"test\" {\n  id = \"vpc-%s\"\n}\n", vpcType, owner)
}
