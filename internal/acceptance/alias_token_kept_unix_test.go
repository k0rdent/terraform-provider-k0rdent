//go:build unix

package acceptance

import (
	"slices"
	"strings"
	"testing"
)

func TestAccAlias_ApplyRefusesHeldCreateToken(t *testing.T) {
	fakeOnly(t, "it reuses a token held in state against the fake")
	t.Parallel()
	for _, tc := range []struct {
		name string
		args []string
	}{
		{name: "default"},
		{name: "no-refresh", args: []string{"-refresh=false"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := newCLIRun(t)
			token := "acc-alias-kept-token-" + tc.name
			first := heldNetwork("a", "", token, "")
			second := heldNetwork("b", "b", token, "  display_name = \"second address\"\n")
			writeAliased(c, first)
			c.destroyOnCleanup()
			c.must("apply", "-auto-approve")
			a, b := networkType+".a", networkType+".b"
			object := generatedProjectPath + accProject + "/networking/networks/" + c.cliInstance(a).Attributes.ID
			uid := c.holds(a, object)
			writeAliased(c, first, second)
			sent := c.sendsNothingTo(object)
			c.must("plan")
			sent("planning the duplicate")
			out, code := c.runCode(append([]string{"apply", "-auto-approve"}, tc.args...)...)
			sent("applying the duplicate")
			if rows := strings.Fields(c.must("state", "list")); code != 1 || !slices.Equal(rows, []string{a}) {
				t.Fatalf("duplicate apply exited %d and left %v, want exit 1 and only %s:\n%s", code, rows, a, out)
			}
			mustSay(t, "the refusal", out, "Another provider alias already holds", "its own `create_token`")
			c.must("plan", "-destroy")
			c.must("state", "rm", a)
			writeAliased(c, second)
			c.must("apply", "-auto-approve")
			if got := c.holds(b, object); got != uid {
				t.Errorf("recovery recorded %s, want original UID %s", got, uid)
			}
			c.must("destroy", "-auto-approve")
		})
	}
}

// The old row is outside a targeted apply. A saved apply gets no refresh of
// the old row either, and the plan command's facts belong to another command.
func TestAccAlias_TokenApplyVisibilityLimits(t *testing.T) {
	fakeOnly(t, "it traces alias visibility against the fake")
	t.Parallel()
	for _, mode := range []string{"target", "saved"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			c := newCLIRun(t)
			token := "acc-alias-token-limit-" + mode
			first := heldNetwork("a", "", token, "")
			second := heldNetwork("b", "b", token, "")
			writeAliased(c, first)
			c.destroyOnCleanup()
			c.must("apply", "-auto-approve")
			a, b := networkType+".a", networkType+".b"
			object := generatedProjectPath + accProject + "/networking/networks/" + c.cliInstance(a).Attributes.ID
			uid := c.holds(a, object)
			writeAliased(c, first, second)
			traceAliasTokenApply(t, c, mode, b, object, uid, "with the held row")
			if rows := strings.Fields(c.must("state", "list")); !slices.Equal(rows, []string{a, b}) {
				t.Fatalf("the apply left rows %v, want both", rows)
			}

			c.must("state", "rm", a, b)
			writeAliased(c, second)
			traceAliasTokenApply(t, c, mode, b, object, uid, "recovering after state loss")
			if rows := strings.Fields(c.must("state", "list")); !slices.Equal(rows, []string{b}) {
				t.Fatalf("recovery left rows %v, want only %s", rows, b)
			}
		})
	}
}

func traceAliasTokenApply(t *testing.T, c *cliRun, mode, addr, object, uid, step string) {
	t.Helper()
	args := []string{"apply", "-auto-approve", "-target=" + addr}
	if mode == "saved" {
		c.must("plan", "-out=visibility.tfplan")
		args = []string{"apply", "visibility.tfplan"}
	}
	sent := c.sendsNothingTo(object)
	cmd := c.command(args...)
	cmd.Env = append(cmd.Env, "TF_LOG=TRACE")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s failed: %v", step, err)
	}
	sent(step)
	reads, changes := 0, 0
	for line := range strings.SplitSeq(string(out), "\n") {
		if !strings.Contains(line, "Received request") || !strings.Contains(line, "tf_resource_type="+networkType) {
			continue
		}
		if strings.Contains(line, "tf_rpc=ReadResource") {
			reads++
		}
		if strings.Contains(line, "tf_rpc=ApplyResourceChange") {
			changes++
		}
	}
	if reads != 0 || changes != 1 {
		t.Errorf("%s got %d reads and %d applies, want no reads and one apply", step, reads, changes)
	}
	if got := c.holds(addr, object); got != uid {
		t.Errorf("%s saved UID %s, want %s", step, got, uid)
	}
	t.Logf("%s: exit 0, %d ReadResource and %d ApplyResourceChange RPCs, saved UID %s", step, reads, changes, uid)
}

// A replacement checks its destination before deleting the old object.
func TestAccAlias_TokenReplacementKeepsTheOldObject(t *testing.T) {
	fakeOnly(t, "it checks the writes of a replacement against the fake")
	t.Parallel()
	k := adoptingKinds()[0]
	const shared = "acc-alias-replace-kept"
	const own = "acc-alias-replace-own"
	c := newCLIRun(t)
	c.destroyOnCleanup()
	first, second := k.block("a", shared, ""), k.block("b", own, inAlias)
	writeAliased(c, first, second)
	c.must("apply", "-auto-approve")
	a, b := k.resource+".a", k.resource+".b"
	heldUID := c.holds(a, k.collection+"/"+shared)
	ownUID := c.holds(b, k.collection+"/"+own)

	writeAliased(c, first, k.block("b", shared, inAlias))
	c.must("plan")
	sentToOld := c.sendsNothingTo(k.collection + "/" + own)
	sentToHeld := c.sendsNothingTo(k.collection + "/" + shared)
	out, code := c.runCode("apply", "-auto-approve")
	sentToOld("refusing the replacement")
	sentToHeld("refusing the replacement")
	if code != 1 {
		t.Errorf("the replacement exited %d, want exit 1:\n%s", code, out)
	}
	mustSay(t, "the refusal", out, "Another provider alias already holds", "the row stays in state")
	if got := c.holds(a, k.collection+"/"+shared); got != heldUID {
		t.Errorf("the kept row changed UID from %s to %s", heldUID, got)
	}
	if got := c.holds(b, k.collection+"/"+own); got != ownUID {
		t.Errorf("the replacement row changed UID from %s to %s", ownUID, got)
	}
	c.must("plan", "-destroy")
	c.must("destroy", "-auto-approve")
	requireNoManagedState(t, c)
}
