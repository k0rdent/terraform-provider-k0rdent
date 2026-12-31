//go:build unix

package acceptance

import (
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"
)

// flatText is an output without Terraform's frame and line breaks.
func flatText(out string) string {
	return strings.Join(strings.Fields(strings.ReplaceAll(out, "│", " ")), " ")
}

// keepsObjects plans and fails if the plan destroys or replaces one of these
// addresses. A user who follows a text applies the plan that it leads to.
func keepsObjects(t *testing.T, c *cliRun, addresses ...string) string {
	t.Helper()
	out, code := c.runCode("plan")
	if code != 0 {
		t.Fatalf("the plan after the advice is refused:\n%s", out)
	}
	for _, address := range addresses {
		if regexp.MustCompile(regexp.QuoteMeta(address) + ` (will be destroyed|must be replaced|is tainted, so (it )?must be replaced)`).MatchString(out) {
			t.Fatalf("the plan after the advice destroys %s:\n%s", address, out)
		}
	}
	return out
}

// TestAccAdviceRows_TaintedShift follows the refusal of a list that got a new
// first element while one of its rows was tainted. Both objects have to survive,
// and the new element has to get one of its own.
func TestAccAdviceRows_TaintedShift(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it follows advice that could delete an object")
	for _, k := range adoptingKinds() {
		t.Run(k.name, func(t *testing.T) {
			t.Parallel()
			id := func(n string) string { return fmt.Sprintf("acc-advice-front-%s-%s", k.name, n) }
			at := func(label string) string { return k.resource + "." + label }
			c := newCLIRun(t)
			c.destroyOnCleanup()
			writeAliased(c, k.block("a", id("x"), ""), k.block("b", id("y"), ""))
			c.must("apply", "-auto-approve")
			uids := map[string]string{}
			for _, n := range []string{"x", "y"} {
				uids[n] = fakeUID(t, k.collection+"/"+id(n))
			}
			kept := func() {
				t.Helper()
				for n, uid := range uids {
					if live := fakeUID(t, k.collection+"/"+id(n)); live != uid {
						t.Fatalf("%s has UID %s, want %s", id(n), live, uid)
					}
				}
			}

			c.must("taint", at("a"))
			writeAliased(c, k.block("a", id("n"), ""), k.block("b", id("x"), ""), k.block("c", id("y"), ""))
			out, code := c.runCode("plan")
			said := flatText(out)
			if code == 0 || !strings.Contains(said, "This plan may exchange the IDs of existing resources") {
				t.Fatalf("the plan wasn't refused for the tainted row:\n%s", out)
			}
			earlier := strings.Index(said, "Give each address its earlier `id` and `create_token` again")
			untaint := strings.Index(said, "run `terraform untaint '<address>'`")
			if earlier < 0 || untaint < 0 {
				t.Fatalf("the refusal doesn't name both steps:\n%s", out)
			}
			if untaint < earlier {
				c.must("untaint", at("a"))
			} else {
				writeAliased(c, k.block("a", id("x"), ""), k.block("b", id("y"), ""), k.block("c", id("n"), ""))
				if out := c.must("plan"); !strings.Contains(out, at("a")+" "+taintedReplaced(t)) {
					t.Errorf("the plan doesn't say that it replaces the tainted row:\n%s", out)
				}
				c.must("untaint", at("a"))
			}
			keepsObjects(t, c, at("a"), at("b"))
			c.must("apply", "-auto-approve")
			kept()
			if out := c.must("plan"); !strings.Contains(out, "No changes.") {
				t.Errorf("the plan after the advice isn't empty:\n%s", out)
			}
			c.must("destroy", "-auto-approve")
			for _, n := range []string{"x", "y", "n"} {
				if k.object(t, id(n)) != "" {
					t.Errorf("the destroy left %s", id(n))
				}
			}
		})
	}
}

// TestAccAdviceRows_OlderAddressLeaves has two addresses with one object, and
// the older one leaves the configuration. If the plan reaches it before the
// newer one, it can only warn. The step it gives has to name the right address.
func TestAccAdviceRows_OlderAddressLeaves(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it follows advice that could delete an object")
	for _, k := range adoptingKinds() {
		for _, serial := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/serial=%t", k.name, serial), func(t *testing.T) {
				t.Parallel()
				id := fmt.Sprintf("acc-advice-older-%s-%t", k.name, serial)
				at := func(label string) string { return k.resource + "." + label }
				args := func(command ...string) []string {
					if serial {
						return append(command, serialRows)
					}
					return command
				}
				newer := strings.Replace(k.block("b", id, ""), fmt.Sprintf("id = %q", id), "id = terraform_data.id.output", 1)
				rest := k.block("other", id+"-other", "") + fmt.Sprintf("resource \"terraform_data\" \"id\" {\n  input = %q\n}\n", id)
				c := newCLIRun(t)
				c.destroyOnCleanup()
				writeAliased(c, k.block("a", id, ""), k.block("other", id+"-other", ""))
				c.must("apply", "-auto-approve")
				uid, other := fakeUID(t, k.collection+"/"+id), fakeUID(t, k.collection+"/"+id+"-other")
				writeAliased(c, k.block("a", id, ""), newer, rest)
				c.must("apply", "-auto-approve")
				if len(c.rowsAt(at("a"))) != 1 || len(c.rowsAt(at("b"))) != 1 {
					t.Fatalf("state holds %v, want the object at a and b", c.heldRows())
				}

				writeAliased(c, newer, rest)
				said := flatText(c.must(args("plan", "-out=rows.tfplan")...))
				// A serial plan reads b first in about one of fifty runs.
				for try := 0; serial && try < 5 && !strings.Contains(said, olderRowWarning); try++ {
					mustSay(t, "the plan", said, "This plan drops the older of two addresses for one object")
					said = flatText(c.must(args("plan", "-out=rows.tfplan")...))
				}
				apply := []string{"apply", "-auto-approve"}
				switch {
				case strings.Contains(said, olderRowWarning):
					address := regexp.MustCompile(regexp.QuoteMeta(olderRowWarning) + ` with (\S+),`).FindStringSubmatch(said)
					if address == nil {
						t.Fatalf("the warning names no address:\n%s", said)
					}
					if strings.Contains(said, "`terraform state rm` for the address that this plan destroys") {
						address[1] = at("a")
					}
					c.must("state", "rm", address[1])
				case serial:
					t.Fatalf("the serial plan doesn't say %q:\n%s", olderRowWarning, said)
				default:
					mustSay(t, "the plan", said, "This plan drops the older of two addresses for one object", "Don't take the newer address out of the state.",
						"If it's another address, only apply this plan from a saved file.",
						"`terraform apply` without the file makes a new plan, which can delete the object.")
					apply = []string{"apply", "rows.tfplan"}
				}
				if t.Failed() {
					t.FailNow()
				}
				deletes := countRequests(t, http.MethodDelete, k.collection+"/"+id)
				c.must(args(apply...)...)
				deletes(0)
				kept := func(id, uid string) {
					t.Helper()
					if k.object(t, id) == "" {
						t.Fatalf("%s is gone", id)
					}
					if live := fakeUID(t, k.collection+"/"+id); live != uid {
						t.Fatalf("%s has UID %s, want %s", id, live, uid)
					}
				}
				kept(id, uid)
				kept(id+"-other", other)
				if len(c.rowsAt(at("a"))) != 0 || len(c.rowsAt(at("b"))) != 1 {
					t.Errorf("state holds %v, want the object at b", c.heldRows())
				}
				if out := c.must(args("plan")...); !strings.Contains(out, "No changes.") {
					t.Errorf("the plan after the advice isn't empty:\n%s", out)
				}
				c.must("destroy", "-auto-approve")
				for _, id := range []string{id, id + "-other"} {
					if k.object(t, id) != "" {
						t.Errorf("the destroy left %s", id)
					}
				}
			})
		}
	}
}

// TestAccAdviceRows_SecondAlias gives an object a second address under another
// provider alias. Later plans can't see both, so the plan of the takeover has to
// say it. The user follows the text, and then removes either address.
func TestAccAdviceRows_SecondAlias(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it follows advice that could delete an object")
	for _, k := range adoptingKinds() {
		for _, gone := range []string{"a", "b"} {
			t.Run(k.name+"/without-"+gone, func(t *testing.T) {
				t.Parallel()
				id := "acc-advice-alias-" + k.name + "-" + gone
				first, second := k.block("a", id, ""), k.block("b", id, inAlias)
				c := newCLIRun(t)
				c.destroyOnCleanup()
				writeAliased(c, first)
				c.must("apply", "-auto-approve")
				uid := fakeUID(t, k.collection+"/"+id)

				writeAliased(c, first, second)
				objects := map[string]string{"a": id, "b": id}
				if strings.Contains(flatText(c.must("plan")), "If another address keeps the "+strings.ReplaceAll(k.name, "-", " ")+", don't apply this plan either.") {
					second = k.block("b", id+"-own", inAlias)
					objects["b"] = id + "-own"
				}
				writeAliased(c, first, second)
				c.must("apply", "-auto-approve")
				stays, block := "b", second
				if gone == "b" {
					stays, block = "a", first
				}
				if live := fakeUID(t, k.collection+"/"+id); live != uid {
					t.Fatalf("the object has UID %s, want %s", live, uid)
				}
				want := fakeUID(t, k.collection+"/"+objects[stays])
				writeAliased(c, block)
				c.must("apply", "-auto-approve")
				if k.object(t, objects[stays]) == "" {
					t.Fatalf("removing %s deleted the object of %s", gone, stays)
				}
				if live := fakeUID(t, k.collection+"/"+objects[stays]); live != want {
					t.Errorf("%s has UID %s, want %s", stays, live, want)
				}
				if out := c.must("plan"); !strings.Contains(out, "No changes.") {
					t.Errorf("the last plan isn't empty:\n%s", out)
				}
				c.must("destroy", "-auto-approve")
				for _, id := range objects {
					if k.object(t, id) != "" {
						t.Errorf("the destroy left %s", id)
					}
				}
			})
		}
	}
}

// TestAccAdviceRows_AliasesThatShare starts after that warning was missed. The
// way out in the guide has to keep the object.
func TestAccAdviceRows_AliasesThatShare(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it follows advice that could delete an object")
	for _, k := range adoptingKinds() {
		for _, out := range []string{"a", "b"} {
			t.Run(k.name+"/"+out, func(t *testing.T) {
				t.Parallel()
				id := "acc-advice-shared-" + k.name + "-" + out
				extra := map[string]string{"a": "", "b": inAlias}
				c := newCLIRun(t)
				c.destroyOnCleanup()
				writeAliased(c, k.block("a", id, ""))
				c.must("apply", "-auto-approve")
				uid := fakeUID(t, k.collection+"/"+id)
				writeAliased(c, k.block("a", id, ""), k.block("b", id, inAlias))
				c.must("apply", "-auto-approve")

				stays := map[string]string{"a": "b", "b": "a"}[out]
				writeAliased(c, k.block(stays, id, extra[stays]), k.block(out, id+"-own", extra[out]))
				mustSay(t, "the plan of a new ID alone", c.must("plan"), k.resource+"."+out+" must be replaced")
				c.must("state", "rm", k.resource+"."+out)
				keepsObjects(t, c, k.resource+"."+stays)
				c.must("apply", "-auto-approve")
				if k.object(t, id) == "" || k.object(t, id+"-own") == "" {
					t.Fatal("an object is missing after the apply")
				}
				if live := fakeUID(t, k.collection+"/"+id); live != uid {
					t.Errorf("the object has UID %s, want %s", live, uid)
				}
				c.must("destroy", "-auto-approve")
				if k.object(t, id) != "" || k.object(t, id+"-own") != "" {
					t.Error("the destroy left an object")
				}
			})
		}
	}
}
