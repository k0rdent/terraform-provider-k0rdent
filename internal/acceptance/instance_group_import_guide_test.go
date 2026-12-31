package acceptance

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

func TestAccInstanceGroup_AdoptsWithUIDFromTheGuide(t *testing.T) {
	t.Parallel()
	c, _, _, _ := newOwnFakeRun(t)
	c.addEnv(testmatrix.RecordEnv, "")
	address := instanceGroupType + ".hosts"
	const id = "training-01-hosts"
	initial := fmt.Sprintf(`
resource %q "hosts" {
  id           = %q
  cluster_type = %q
  node_pool    = { gpu-workers = { size = 2 } }
}
`, instanceGroupType, id, clusterTypeRef)
	c.write(initial)
	c.must("apply", "-auto-approve")
	before := c.rowsAt(address)
	if len(before) != 1 || before[0].uid == "" {
		t.Fatalf("initial apply left %v, want a group with a UID", before)
	}
	t.Cleanup(func() {
		c.write(initial)
		if len(c.rowsAt(address)) == 0 {
			c.must("import", address, id)
		}
		c.must("destroy", "-auto-approve")
	})
	config := groupAdoptionExample(t, before[0].uid)
	c.must("state", "rm", address)
	c.write(config)
	func() {
		untouched := c.sendsNothingTo(poolComputeCollection("instance-groups") + "/" + id)
		defer untouched("the import guide's adoption example")
		c.must("apply", "-auto-approve")
	}()
	if after := c.rowsAt(address); len(after) != 1 || after[0].uid != before[0].uid {
		t.Fatalf("adoption left %v, want the group's original UID %q", after, before[0].uid)
	}
	requirePoolPlanExit(t, c, 0)
	c.write(groupAdoptUIDLine.ReplaceAllString(config, ""))
	untouched := c.sendsNothingTo(poolComputeCollection("instance-groups") + "/" + id)
	defer untouched("removing adopt_uid after recovery")
	c.must("apply", "-auto-approve")
	requirePoolPlanExit(t, c, 0)
}

var groupAdoptUIDLine = regexp.MustCompile(`(?m)^  adopt_uid\s*=\s*"[^"]+"$`)

func groupAdoptionExample(t *testing.T, uid string) string {
	t.Helper()
	guide, err := os.ReadFile("../../docs/guides/import.md")
	if err != nil {
		t.Fatal(err)
	}
	fence := strings.Repeat("`", 3)
	start := "\n" + fence + "hcl\nresource \"k0rdent_instance_group\" \"hosts\" {"
	_, recovery, _ := strings.Cut(string(guide), "\n## Recover a create after a lost runner\n")
	_, after, found := strings.Cut(recovery, start)
	block, _, closed := strings.Cut(after, "\n"+fence+"\n")
	if !found || !closed || !groupAdoptUIDLine.MatchString(block) {
		t.Fatal("the import guide has no instance group example with an adoption UID")
	}
	block = groupAdoptUIDLine.ReplaceAllString(block, "  "+adoptLine(uid))
	return strings.TrimPrefix(start, "\n"+fence+"hcl\n") + block + fmt.Sprintf(`

variable "cluster_type" {
  default = %q
}
`, clusterTypeRef)
}
