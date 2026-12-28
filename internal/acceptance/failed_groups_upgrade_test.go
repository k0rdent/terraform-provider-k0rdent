package acceptance

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestAccRepair_GroupChangeBesideAnUpgrade simulates a failed security group
// change during an apply that also changes the version. The next apply must
// retry the group change before upgrading.
func TestAccRepair_GroupChangeBesideAnUpgrade(t *testing.T) {
	t.Parallel()
	fakeOnly(t, markerOnly)
	config := func(name, groups string, version int, extra string) string {
		return strings.Replace(markedCluster(name, groups, extra), clusterTypeRef, inferenceVersion(version), 1)
	}
	for _, then := range []string{"apply", "saved", "keep", "destroy"} {
		t.Run(then, func(t *testing.T) {
			t.Parallel()
			name := "rep-gv-" + then
			c := newCLIRun(t)
			c.write(config(name, "[]", 1, ""))
			c.must("apply", "-auto-approve")
			uid := fakeUID(t, clusterAPIPath(name))
			c.write(config(name, groupsBA, 4, ""))
			c.step("the group change that fails", 1, "render did not land", "apply", "-auto-approve")
			switch then {
			case "apply":
				c.step("apply again", 0, "The plan sends the configured `security_groups` again", "apply", "-auto-approve")
			case "saved":
				saved := filepath.Join(c.dir, "saved")
				c.step("the plan", 0, "This plan upgrades the cluster in 2 steps", "plan", "-out="+saved)
				c.step("apply the saved plan", 0, "", "apply", saved)
			case "keep":
				kept := "  on_failed = \"keep\"\n"
				c.write(config(name, groupsBA, 4, kept))
				c.step("apply with the failure kept", 1, versionRefused, "apply", "-auto-approve")
				if state := rowOf(t, clusterAPIPath(name)).State; state != "failed" {
					t.Errorf("a refused apply left the cluster %s", state)
				}
				fallthrough
			case "destroy":
				destroyUnreferenced(c)
				return
			}
			requireInferenceVersion(t, name, 4)
			if got := len(rowOf(t, clusterAPIPath(name)).SecurityGroups); got != 2 {
				t.Errorf("the cluster holds %d groups, want 2", got)
			}
			if got := fakeUID(t, clusterAPIPath(name)); got != uid {
				t.Errorf("the cluster went from uid %s to %s", uid, got)
			}
			c.step("plan after it", 0, "No changes", "plan", "-detailed-exitcode")
			c.must("destroy", "-auto-approve")
		})
	}
}
