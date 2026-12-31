//go:build unix

package acceptance

import (
	"fmt"
	"os/exec"
	"strings"
	"testing"
)

// TestAccExplicitCreate_MovesIDsBesideAForgottenRow gives the ID of a forgotten
// row to one address, and that address's ID to a new one. OpenTofu refreshes the
// forgotten row and never tells the provider that it leaves, so the plan is
// refused there. The refusal's own steps then make the move.
func TestAccExplicitCreate_MovesIDsBesideAForgottenRow(t *testing.T) {
	fakeOnly(t, "it moves IDs against the fake")
	t.Parallel()
	eachAdoptingKind(t, func(t *testing.T, k adoptingKind) {
		t.Run("move", func(t *testing.T) { t.Parallel(); movesBesideAForgottenRow(t, k, false) })
		t.Run("keys", func(t *testing.T) { t.Parallel(); movesKeysBesideAForgottenRow(t, k) })
		t.Run("destroy", func(t *testing.T) { t.Parallel(); movesBesideAForgottenRow(t, k, true) })
	})
}

func movesBesideAForgottenRow(t *testing.T, k adoptingKind, destroy bool) {
	t.Helper()
	c := newCLIRun(t)
	prefix := fmt.Sprintf("acc-forgotten-%s-%t", k.name, destroy)
	ids := []string{prefix + "-a", prefix + "-b", prefix + "-beside"}
	beside := k.block("beside", ids[2], "")
	writeAliased(c, k.block("main", ids[0], ""), k.block("old", ids[1], ""), beside)
	c.must("apply", "-auto-approve")
	uids := map[string]string{}
	for _, id := range ids {
		uids[id] = fakeUID(t, k.collection+"/"+id)
	}
	kept := func(step string) {
		t.Helper()
		for id, uid := range uids {
			if k.object(t, id) == "" {
				t.Errorf("%s deleted %s", step, id)
			} else if live := fakeUID(t, k.collection+"/"+id); live != uid {
				t.Errorf("%s made %s again, uid %s in place of %s", step, id, live, uid)
			}
		}
	}
	untouched := c.sendsNothingTo(k.collection + "/" + ids[2])
	forget := fmt.Sprintf("removed {\n  from = %s.old\n  lifecycle {\n    destroy = false\n  }\n}\n", k.resource)
	moved := []string{forget, k.block("main", ids[1], ""), k.block("new", ids[0], ""), beside}

	writeAliased(c, moved...)
	if underOpenTofu(t) {
		for _, command := range [][]string{{"plan"}, {"apply", "-auto-approve"}, {"destroy", "-auto-approve"}} {
			out, code := c.runCode(command...)
			if code != 1 {
				t.Errorf("%s exited %d, want a refusal:\n%s", command[0], code, out)
			}
			mustSay(t, command[0], out, "This plan may exchange the IDs of existing resources", fmt.Sprintf("the address with the ID %q is tainted, is forgotten by a `removed` block", ids[1]),
				fmt.Sprintf("keep the block, run this command for each of these IDs in this order, %q, and plan again:", ids[0]),
				"terraform state mv '<address that has the ID now>' '<address that gets it>'", "`terraform destroy` ignores that block and deletes the object too",
				"unless you first run `terraform state rm '<address>'` for it", "terraform destroy -refresh=false")
			kept(command[0])
		}
	}
	if destroy {
		c.must("state", "rm", k.resource+".old")
		c.must("destroy", "-auto-approve", "-refresh=false")
		for i, id := range ids {
			if forgotten := i == 1; (k.object(t, id) != "") != forgotten {
				t.Errorf("%s after the destroy without a refresh: kept %t, want %t", id, !forgotten, forgotten)
			}
		}
		requireNoManagedState(t, c)
		writeAliased(c, k.block("old", ids[1], ""))
		c.must("apply", "-auto-approve")
		if live := fakeUID(t, k.collection+"/"+ids[1]); live != uids[ids[1]] {
			t.Errorf("the forgotten object has the UID %s, want %s", live, uids[ids[1]])
		}
		c.must("destroy", "-auto-approve")
		return
	}
	// Terraform doesn't refuse the plan. The same step keeps it from replacing
	// the object there.
	c.must("state", "mv", k.resource+".main", k.resource+".new")
	c.must("apply", "-auto-approve")
	kept("the move")
	c.must("plan", "-detailed-exitcode")
	untouched("the move")
	c.must("destroy", "-auto-approve")
	for _, id := range ids {
		if left := k.object(t, id); left != "" {
			t.Errorf("destroy left %s", left)
		}
	}
	requireNoManagedState(t, c)
}

// movesKeysBesideAForgottenRow passes the IDs on over two rows of a `for_each`,
// and types the printed command into a shell with their addresses.
func movesKeysBesideAForgottenRow(t *testing.T, k adoptingKind) {
	t.Helper()
	const move = "terraform state mv '<address that has the ID now>' '<address that gets it>'"
	c := newCLIRun(t)
	prefix := "acc-forgotten-keys-" + k.name
	// The moves aren't in name order.
	first, second, last := prefix+"-c", prefix+"-b", prefix+"-a"
	keyed := func(ids ...string) string {
		each := "  for_each = {\n"
		for i, key := range []string{"one", "two 2", "new"}[:len(ids)] {
			each += fmt.Sprintf("    %q = %q\n", key, ids[i])
		}
		return fmt.Sprintf("resource %q \"main\" {\n%s  }\n  id = each.value\n  create_token = \"token-${each.value}\"\n%s}\n", k.resource, each, k.fields)
	}
	writeAliased(c, keyed(first, second), k.block("old", last, ""))
	c.must("apply", "-auto-approve")
	uids := map[string]string{}
	for _, id := range []string{first, second, last} {
		uids[id] = fakeUID(t, k.collection+"/"+id)
	}

	writeAliased(c, fmt.Sprintf("removed {\n  from = %s.old\n  lifecycle {\n    destroy = false\n  }\n}\n", k.resource), keyed(second, last, first))
	if underOpenTofu(t) {
		out, code := c.runCode("plan")
		if code != 1 {
			t.Errorf("plan exited %d, want a refusal:\n%s", code, out)
		}
		mustSay(t, "plan", out, move, fmt.Sprintf("run this command for each of these IDs in this order, %q, %q, and plan again:", first, second))
	}
	for _, step := range [][2]string{{"one", "new"}, {"two 2", "one"}} {
		typed := strings.NewReplacer("terraform", "'"+c.terraform+"'",
			"<address that has the ID now>", fmt.Sprintf("%s.main[%q]", k.resource, step[0]),
			"<address that gets it>", fmt.Sprintf("%s.main[%q]", k.resource, step[1])).Replace(move)
		shell := exec.Command("/bin/sh", "-c", typed)
		shell.Dir, shell.Env = c.dir, c.command().Env
		if out, err := shell.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v\n%s", typed, err, out)
		}
	}
	c.must("apply", "-auto-approve")
	for id, uid := range uids {
		if live := fakeUID(t, k.collection+"/"+id); live != uid {
			t.Errorf("the move made %s again, uid %s in place of %s", id, live, uid)
		}
	}
	c.must("plan", "-detailed-exitcode")
	c.must("destroy", "-auto-approve")
	requireNoManagedState(t, c)
}
