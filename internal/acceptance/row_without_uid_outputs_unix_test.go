//go:build unix

package acceptance

import (
	"fmt"
	"strings"
	"testing"
)

// TestAccRowWithoutUID_OthersSeeOnlyTheUID checks that other resources,
// outputs, and JSON plans only ever see a real UID or none.
func TestAccRowWithoutUID_OthersSeeOnlyTheUID(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it edits state")
	const name = "uid-outputs"
	k := rowKinds()[0]
	c, uid := k.leftByFirstRelease(t, name)
	c.write(k.config(name, "after") + formatted(fmt.Sprintf(`
output "uid" {
  value = %[1]s.uid
}
resource %[2]q "user" {
  id = "uid-user"
  description = "for ${%[1]s.uid}"
}
`, k.address(), securityGroupType)))
	if out := c.must("show", "-json"); strings.Contains(out, uid) {
		t.Fatalf("the row still has its UID:\n%s", out)
	}
	c.must("plan", "-out=saved.tfplan", withoutRefresh)
	if out := c.must("show", "saved.tfplan"); !strings.Contains(out, "(known after apply)") || strings.Contains(out, `"for `) {
		t.Errorf("the saved plan doesn't leave the UID to the apply:\n%s", out)
	}
	c.must("apply", "saved.tfplan")
	if got := strings.TrimSpace(c.must("output", "-raw", "uid")); got != uid {
		t.Errorf("the output is %q, want %q", got, uid)
	}
	c.step("the next plan", 0, "No changes", "plan", "-detailed-exitcode")
	c.must("destroy", "-auto-approve")
}
