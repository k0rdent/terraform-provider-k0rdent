//go:build unix

package acceptance

import (
	"fmt"
	"strings"
	"testing"
)

// TestAccAdvice_Derived follows the warning about an object that has the ID which
// a create derives from its `create_token`. A rename without a `moved` block leads
// there, and so does a second address. A second object has to stay untouched.
func TestAccAdvice_Derived(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it follows advice that could delete an object")
	collection := generatedProjectPath + accProject + "/networking/networks"
	block := func(label, token, extra string) string {
		return fmt.Sprintf("resource %q %q {\n  create_token = %q\n%s%s}\n", networkType, label, token, extra,
			generatedNetworkFabric+"  allow_replace = true\n")
	}
	for _, renamed := range []bool{true, false} {
		t.Run(fmt.Sprintf("renamed=%t", renamed), func(t *testing.T) {
			t.Parallel()
			token := fmt.Sprintf("acc-advice-derived-%t", renamed)
			first, beside, second := block("a", token, ""), block("c", token+"-beside", ""), block("b", token, inAlias)
			c := newCLIRun(t)
			c.destroyOnCleanup()
			writeAliased(c, first, beside)
			c.must("apply", "-auto-approve")
			idAt := func(label string) string {
				t.Helper()
				return stateShown(t, c.must("state", "show", networkType+"."+label), "id")
			}
			id, besideID := idAt("a"), idAt("c")
			uid, besideUID := fakeUID(t, collection+"/"+id), fakeUID(t, collection+"/"+besideID)

			blocks := []string{second, beside}
			if !renamed {
				blocks = append(blocks, first)
			}
			writeAliased(c, blocks...)
			said := flatText(c.must("plan"))
			mustSay(t, "the plan", said, "An object already exists at the derived ID", "don't apply it", "Add a `moved` block from that address to this one",
				"If another address keeps the network, don't apply this plan either.", "its own `create_token`")
			if renamed {
				blocks = append(blocks, fmt.Sprintf("moved {\n  from = %[1]s.a\n  to   = %[1]s.b\n}\n", networkType))
			} else {
				blocks[0] = block("b", token+"-own", inAlias)
			}
			writeAliased(c, blocks...)
			keepsObjects(t, c, networkType+".a", networkType+".b", networkType+".c")
			c.must("apply", "-auto-approve")
			if fakeUID(t, collection+"/"+id) != uid || fakeUID(t, collection+"/"+besideID) != besideUID {
				t.Fatal("an object was deleted and created again")
			}
			b := idAt("b")
			if renamed != (b == id) {
				t.Errorf("b has the ID %s, the first object has %s", b, id)
			}
			if out := c.must("plan"); !strings.Contains(out, "No changes.") {
				t.Errorf("the last plan isn't empty:\n%s", out)
			}
			c.must("destroy", "-auto-approve")
			for _, gone := range []string{id, besideID, b} {
				if status, _, err := readFake(collection + "/" + gone); err != nil || status != 404 {
					t.Errorf("the destroy left %s: %d %v", gone, status, err)
				}
			}
		})
	}
}

// stateShown is the value of a string attribute in the output of `state show`.
func stateShown(t *testing.T, out, name string) string {
	t.Helper()
	for line := range strings.Lines(out) {
		if key, value, ok := strings.Cut(line, " = "); ok && strings.TrimSpace(key) == name {
			return strings.Trim(strings.TrimSpace(value), `"`)
		}
	}
	t.Fatalf("no %s in:\n%s", name, out)
	return ""
}
