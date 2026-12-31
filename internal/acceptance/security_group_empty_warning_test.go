package acceptance

import (
	"fmt"
	"strings"
	"testing"
)

func TestAccSecurity_EmptyGroupPlanWarns(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it changes and destroys a group to check the empty rule warning")
	c := newCLIRun(t)
	const id = "acc-empty-rules-warning"
	const warning = "Warning: Security group has no rules"
	empty := fmt.Sprintf("resource %q \"test\" { id = %q }\n", securityGroupType, id)
	c.write(empty)
	if out := c.must("plan"); !strings.Contains(out, warning) {
		t.Errorf("empty group create plan did not warn:\n%s", out)
	}

	c.write(dynamicIngressConfig(id, "tcp", "443"))
	c.destroyOnCleanup()
	if out := c.must("apply", "-auto-approve"); strings.Contains(out, warning) {
		t.Errorf("group with a rule warned:\n%s", out)
	}

	c.write(empty)
	if out := c.must("plan"); !strings.Contains(out, warning) {
		t.Errorf("plan removing the last rule did not warn:\n%s", out)
	}
	c.must("destroy", "-auto-approve")
	requireNoManagedState(t, c)
}
