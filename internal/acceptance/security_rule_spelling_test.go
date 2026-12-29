package acceptance

import (
	"fmt"
	"maps"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// The platform stores a rule's empty name as none, and its prefixes and ports
// as typed values. State keeps the configured spelling of the same value.
func TestAccNormalized_SecurityGroupRules(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		skipTest(t, "the CLI sequence runs on unix")
	}
	fakeOnly(t, countsServed)
	for _, tc := range []struct{ name, attribute, configured, answered, changed string }{
		{"name", "name", "", "", "ssh"},
		{"source", "source_prefix", "2001:DB8:0::/32", "2001:db8::/32", "2001:db8::/33"},
		{"destination", "destination_prefix", "2001:0db8::/32", "2001:db8::/32", "::/0"},
		{"port", "destination_port_range", "0080", "80", "81"},
		{"ports", "source_port_range", "0080-0443", "80-443", "80-444"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			id := "acc-normalized-" + tc.name
			path := "/v1/regions/" + accRegion + "/projects/" + accProject + "/networking/security-groups/" + id
			config := func(value string) string {
				rule := map[string]string{"source_prefix": "2001:db8:1::/48", "destination_prefix": "2001:db8:2::/48"}
				rule[tc.attribute] = value
				var fields strings.Builder
				for _, name := range slices.Sorted(maps.Keys(rule)) {
					fmt.Fprintf(&fields, "      %s = %q\n", name, rule[name])
				}
				return fmt.Sprintf(`
resource %q "test" {
  id = %q
  dynamic "ingress" {
    for_each = ["permit", "deny"]
    content {
      action   = ingress.value
      protocol = "tcp"
%s    }
  }
}
`, securityGroupType, id, fields.String())
			}
			c := newCLIRun(t)
			c.write(formatHCL(config(tc.configured)))
			c.destroyOnCleanup()
			c.must("apply", "-auto-approve")
			requireNoChanges(t, c, "the create")

			patched := countRequests(t, "PATCH", path)
			answered := fmt.Sprintf("%q: %q", tc.attribute, tc.answered)
			if tc.answered == "" {
				answered = fmt.Sprintf("%q: null", tc.attribute)
			}
			rewriteState(t, c, fmt.Sprintf("%q: %q", tc.attribute, tc.configured), answered)
			c.must("apply", "-auto-approve")
			requireNoChanges(t, c, "an apply over an earlier provider's state")
			c.must("state", "rm", securityGroupAddr)
			c.must("import", securityGroupAddr, id)
			c.must("apply", "-auto-approve")
			requireNoChanges(t, c, "an import")
			patched(0)

			if err := patchFake(path, `{"rules":{"ingress":[],"egress":[]}}`); err != nil {
				t.Fatal(err)
			}
			if out, code := c.runCode("plan", "-detailed-exitcode"); code != 2 {
				t.Fatalf("the plan after an outside change exited %d, want 2:\n%s", code, out)
			}
			c.must("apply", "-auto-approve")
			requireNoChanges(t, c, "repairing an outside change")

			c.write(formatHCL(config(tc.changed)))
			if out, code := c.runCode("plan", "-detailed-exitcode"); code != 2 {
				t.Fatalf("the plan for a real change exited %d, want 2:\n%s", code, out)
			}
			c.must("apply", "-auto-approve")
			requireNoChanges(t, c, "a real change")
			// The outside change, its repair, and the real change.
			patched(3)
		})
	}
}
