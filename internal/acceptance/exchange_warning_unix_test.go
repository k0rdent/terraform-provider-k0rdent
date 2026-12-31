//go:build unix

package acceptance

import (
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"testing"
)

// TestAccExplicitCreate_WarnsOfAnUnseenExchange gives two addresses each other's
// ID in plans that can't see both rows. Following the warning word for word has
// to keep both objects, and one beside them.
func TestAccExplicitCreate_WarnsOfAnUnseenExchange(t *testing.T) {
	fakeOnly(t, "it follows advice that could delete an object")
	t.Parallel()
	eachAdoptingKind(t, func(t *testing.T, k adoptingKind) {
		for _, tc := range []unseenExchange{
			{name: "tainted", taint: true, args: []string{"-refresh=false"}},
			{name: "target", args: []string{"-target=" + k.resource + ".a"}},
			{name: "alias", alias: inAlias},
		} {
			for _, first := range []bool{false, true} {
				if first && k.resource != networkType {
					continue
				}
				t.Run(fmt.Sprintf("%s/create-first=%t", tc.name, first), func(t *testing.T) {
					t.Parallel()
					tc := tc
					tc.name = fmt.Sprintf("acc-unseen-%s-%s-%t", k.name, tc.name, first)
					tc.extra = fmt.Sprintf("  lifecycle {\n    create_before_destroy = %t\n  }\n", first)
					tc.check(t, k)
				})
			}
		}
	})
}

type unseenExchange struct {
	name, alias, extra string
	taint              bool
	args               []string
}

func (tc unseenExchange) check(t *testing.T, k adoptingKind) {
	t.Helper()
	c := newCLIRun(t)
	c.destroyOnCleanup()
	ids := []string{tc.name + "-1", tc.name + "-2", tc.name + "-beside"}
	write := func(a, b string) {
		writeAliased(c, k.block("a", a, tc.extra), k.block("b", b, tc.alias+tc.extra), k.block("beside", ids[2], ""))
	}
	write(ids[0], ids[1])
	c.must("apply", "-auto-approve")
	uids := map[string]string{}
	for _, id := range ids {
		uids[id] = fakeUID(t, k.collection+"/"+id)
	}
	untouched := c.sendsNothingTo(k.collection + "/" + ids[2])
	// a has the tainted object, and b has it after the move.
	untaint := func(address string) {
		if tc.taint {
			c.must("untaint", k.resource+"."+address)
		}
	}
	settles := func(step string) {
		t.Helper()
		c.must(append([]string{"apply", "-auto-approve"}, tc.args...)...)
		for id, uid := range uids {
			if k.object(t, id) == "" {
				t.Fatalf("%s deleted %s", step, id)
			}
			if live := fakeUID(t, k.collection+"/"+id); live != uid {
				t.Fatalf("%s made %s again, uid %s in place of %s", step, id, live, uid)
			}
		}
		c.must("plan", "-detailed-exitcode")
	}
	exchange := func() (warning string) {
		t.Helper()
		if tc.taint {
			c.must("taint", k.resource+".a")
		}
		write(ids[1], ids[0])
		_, warning, found := strings.Cut(flatText(c.must(append([]string{"plan"}, tc.args...)...)), "This plan replaces the "+strings.ReplaceAll(k.name, "-", " "))
		if !found {
			t.Fatal("the plan doesn't warn of the replacement")
		}
		return warning
	}

	exchange()
	write(ids[0], ids[1])
	untaint("a")
	settles("going back to the earlier IDs")

	// Under two aliases both rows warn, with the same three commands.
	commands := printedMove.FindAllString(exchange(), 3)
	for _, command := range commands {
		typed := strings.NewReplacer("terraform", "'"+c.terraform+"'", "<address 1>", k.resource+".a", "<address 2>", k.resource+".b",
			"<unused address>", k.resource+".unused").Replace(command)
		shell := exec.Command("/bin/sh", "-c", typed)
		shell.Dir, shell.Env = c.dir, c.command().Env
		if out, err := shell.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v\n%s", typed, err, out)
		}
	}
	if len(commands) > 0 {
		untaint("b")
	}
	settles("the apply after the printed commands")
	untouched("the exchange")

	// Now the earlier IDs are the exchange. The way out for a destroy has to work.
	if tc.taint {
		c.must("taint", k.resource+".a")
	}
	write(ids[0], ids[1])
	c.must("destroy", "-auto-approve", "-refresh=false")
	for _, id := range ids {
		if left := k.object(t, id); left != "" {
			t.Errorf("destroy left %s", left)
		}
	}
	requireNoManagedState(t, c)
}

var printedMove = regexp.MustCompile(`terraform state mv '[^']+' '[^']+'`)
