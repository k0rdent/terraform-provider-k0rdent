//go:build unix

package acceptance

import (
	"strings"
	"testing"
)

// TestAccAddressDelete_ForgettingAStoppedReplacement takes the new row of a
// stopped create_before_destroy replacement out of the state, after a refresh
// counted it for the deposed copy. Both rows have takeover marks. Terraform
// takes the deposed copy out with it, so no later apply can drop that copy on
// an old count and leave the object without a row.
func TestAccAddressDelete_ForgettingAStoppedReplacement(t *testing.T) {
	fakeOnly(t, "it stops a replacement twice against the fake")
	t.Parallel()
	for _, how := range []string{"state-rm", "removed"} {
		for _, tc := range orderedRowKinds("acc-addr-forget-" + how) {
			t.Run(tc.name+"/"+how, func(t *testing.T) {
				t.Parallel()
				name := "acc-addr-forget-" + how + "-" + tc.name
				r := stopOrderedReplacement(t, tc, name)
				address := tc.resource + ".test"
				adopt := ""
				if needsAdoptUID(tc.resource) {
					adopt = "  " + adoptLine(r.uid) + "\n"
				}
				base := orderedReplacementConfig(tc, name, adopt)
				r.c.write(formatHCL(base))
				r.c.must("apply", "-auto-approve", serialRows)
				leaveSplitDeposed(t, r.c, base, address, "apply", serialRows)
				r.c.must("apply", "-refresh-only", "-auto-approve", serialRows)
				if state := r.c.must("state", "pull"); !strings.Contains(state, `"deposed":`) {
					t.Fatal("the second stop left no deposed copy")
				}
				if how == "state-rm" {
					r.c.must("state", "rm", address)
				} else {
					r.c.write(formatHCL(tc.parent + orderedRowGate(name) +
						"removed {\n  from = " + address + "\n  lifecycle {\n    destroy = false\n  }\n}\n"))
					r.c.must("apply", "-auto-approve", "-refresh=false", serialRows)
				}
				if state := r.c.must("state", "pull"); strings.Contains(state, `"deposed":`) {
					t.Fatalf("%s left the deposed copy without its new row:\n%s", how, state)
				}
				if strings.Contains(r.c.must("state", "list"), address) {
					t.Fatalf("%s left %s in the state", how, address)
				}
				r.requireKept()
				// Nothing manages the object now. It goes before the cleanup's destroy, which can't delete a parent that still has it.
				t.Cleanup(func() { removeGeneratedCreateFixture(t, r.api) })
				t.Logf("%s took both rows of %s out of the state, sent no DELETE, and UID %s is still live", how, address, r.uid)
			})
		}
	}
}
