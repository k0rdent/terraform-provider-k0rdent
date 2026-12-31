//go:build unix

package acceptance

import (
	"fmt"
	"strings"
	"testing"
)

func TestAccAliasApply_RefusesHeldTokenWhenIDIsKnownLate(t *testing.T) {
	fakeOnly(t, "it reuses a held token with an ID known only at apply")
	t.Parallel()
	k := adoptingKinds()[0]
	const id = "acc-alias-held-late-id"
	first := k.block("a", id, "")
	second := strings.Replace(k.block("b", id, inAlias), fmt.Sprintf("id = %q", id), "id = terraform_data.name.output", 1)
	name := fmt.Sprintf("resource \"terraform_data\" \"name\" {\n  input = %q\n}\n", id)
	c := newCLIRun(t)
	c.destroyOnCleanup()
	writeAliased(c, first)
	c.must("apply", "-auto-approve")
	addr := k.resource + ".a"
	object := k.collection + "/" + id
	uid := c.holds(addr, object)

	writeAliased(c, first, second, name)
	untouched := c.sendsNothingTo(object)
	out, code := c.runCode("apply", "-auto-approve")
	untouched("refusing the duplicate with a late ID")
	if code != 1 {
		t.Errorf("duplicate apply exited %d, want exit 1:\n%s", code, out)
	}
	mustSay(t, "apply", out, "The ID is known only at apply", "Another provider alias already holds the network")
	if state := c.heldRows(); len(state) != 1 || len(state[addr]) != 1 || state[addr][0].uid != uid {
		t.Errorf("duplicate apply left %v, want only the original row at %s", state, addr)
	}
}
