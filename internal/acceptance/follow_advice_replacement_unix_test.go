//go:build unix

package acceptance

import (
	"fmt"
	"strings"
	"testing"
)

// TestAccAdviceReplacement_SecondAlias gives an address that has an object of its
// own the ID and token of another alias's object. The plan has to say so before
// both hold it, because no later plan can tell that they do. A row that finished
// its own create after a lost run looks the same. If the user applies anyway, the
// guide's step has to keep the object.
func TestAccAdviceReplacement_SecondAlias(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it follows advice that could delete an object")
	const keeps, later, stop = `If another address has %q or gets the ID %q, also under another provider alias, don't apply this plan.`,
		"or leave one object with two addresses, and removing one of those later can delete it.",
		"Give each address its earlier `id` and `create_token` again."
	for _, k := range adoptingKinds() {
		t.Run(k.name, func(t *testing.T) {
			t.Parallel()
			id := "acc-advice-swap-" + k.name
			first, own, beside := k.block("a", id, ""), k.block("b", id+"-own", inAlias), k.block("c", id+"-beside", "")
			taken := k.block("b", id, inAlias)
			c := newCLIRun(t)
			c.destroyOnCleanup()
			writeAliased(c, first, own, beside)
			c.must("apply", "-auto-approve")
			uid, besideUID := fakeUID(t, k.collection+"/"+id), fakeUID(t, k.collection+"/"+id+"-beside")
			untouched := func(when string) {
				t.Helper()
				if live := fakeUID(t, k.collection+"/"+id); live != uid {
					t.Fatalf("%s: the object has UID %s, want %s", when, live, uid)
				}
				if live := fakeUID(t, k.collection+"/"+id+"-beside"); live != besideUID {
					t.Fatalf("%s: the second object has UID %s, want %s", when, live, besideUID)
				}
			}

			writeAliased(c, first, taken, beside)
			plan := flatText(c.must("plan"))
			mustSay(t, "the plan of the replacement", plan, fmt.Sprintf(keeps, id, id+"-own"), later, stop)

			// The step: b gets its earlier ID and token back.
			writeAliased(c, first, own, beside)
			if out := c.must("plan"); !strings.Contains(out, "No changes.") {
				t.Fatalf("the plan after the step isn't empty:\n%s", out)
			}
			untouched("after the step")

			// The warning was missed, and both addresses hold the object.
			writeAliased(c, first, taken, beside)
			c.must("apply", "-auto-approve")
			untouched("after the takeover")
			// The guide's step: b leaves the state, and then gets its own ID and token.
			c.must("state", "rm", k.resource+".b")
			writeAliased(c, first, own, beside)
			keepsObjects(t, c, k.resource+".a", k.resource+".c")
			c.must("apply", "-auto-approve")
			untouched("after the row was taken out")
			c.must("destroy", "-auto-approve")
			for _, gone := range []string{id, id + "-own", id + "-beside"} {
				if k.object(t, gone) != "" {
					t.Errorf("the destroy left %s", gone)
				}
			}
		})
	}
}
