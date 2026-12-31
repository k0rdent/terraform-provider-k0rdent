//go:build unix

package acceptance

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
)

// The new address names the object by UID, but gives an `id` that's free or that
// another object has, and that only the apply knows. The plan can't refuse it, so
// it warns. The create ends before the old address's delete starts.
// The delete then has to keep the object. A plain destroy still deletes it.
func TestAccAdoptUID_AWrongIDKeepsTheObject(t *testing.T) {
	fakeOnly(t, "it orders requests in front of the fake")
	t.Parallel()
	eachAdoptingKind(t, func(t *testing.T, k adoptingKind) {
		for _, there := range []string{"free", "taken"} {
			t.Run(there, func(t *testing.T) {
				t.Parallel()
				id := "acc-uid-missed-" + k.name + "-" + there
				r := startRename(t, newCLIRun(t), k, id, "", oldAddressWaits(k, 1))
				if there == "taken" {
					other := newCLIRun(t)
					other.write(strings.Replace(k.block("x", id+"-b", ""), `"token-`, `"theirs-`, 1))
					other.destroyOnCleanup()
					other.must("apply", "-auto-approve")
				}
				late := strings.Replace(k.block("b", id+"-b", "  "+adoptLine(r.uid)+"\n"), fmt.Sprintf("id = %q", id+"-b"), "id = terraform_data.late.output", 1)
				late += fmt.Sprintf("resource \"terraform_data\" \"late\" {\n  input = %q\n}\n", id+"-b")
				writeAliased(r.c, late, oldAddressWaits(k, 0))
				mustSay(t, "the plan", r.c.must("plan", "-out=rename.tfplan"), "This plan can delete the object in `adopt_uid`")
				end := r.apply(t, orderGates{claimFails: true, claims: func(*http.Request) bool { return false }}, "rename.tfplan")
				if end.code != 1 || end.live != r.uid || slices.Contains(end.sent, r.deletes()) {
					t.Fatalf("the apply exited %d with uid %q on the platform and the writes %q, want 1, %q and no delete:\n%s",
						end.code, end.live, end.sent, r.uid, end.out)
				}
				mustSay(t, "the apply", end.out, "is moving to another address", "that create failed or ended without taking it over", "Nothing was deleted")
				r.c.requireRow(k.resource+".a", r.uid, "after the refusal")
				// The next plan knows the ID. If the create failed, it refuses.
				r.c.must("destroy", "-auto-approve", "-refresh=false")
				requireNoManagedState(t, r.c)
				if left := k.object(t, id); left != "" {
					t.Errorf("destroy left %s", left)
				}
			})
		}
	})
}

// After a takeover, the configuration can keep its `adopt_uid` line. A later
// replacement by another ID still deletes the object in that line.
func TestAccAdoptUID_ALeftoverLineAllowsTheReplacement(t *testing.T) {
	fakeOnly(t, "it counts deletes at the fake")
	t.Parallel()
	eachAdoptingKind(t, func(t *testing.T, k adoptingKind) {
		for _, order := range []string{"delete-first", "create-first"} {
			t.Run(order, func(t *testing.T) {
				t.Parallel()
				id, more := "acc-uid-kept-"+k.name+"-"+order, ""
				if order == "create-first" {
					more = "  lifecycle {\n    create_before_destroy = true\n  }\n"
				}
				c := newCLIRun(t)
				c.destroyOnCleanup()
				c.write(formatHCL(k.block("a", id, more)))
				c.must("apply", "-auto-approve")
				object := k.collection + "/" + id
				more += "  " + adoptLine(fakeUID(t, object)) + "\n"
				c.write(formatHCL(k.block("a", id, more)))
				c.must("apply", "-auto-approve")
				c.write(formatHCL(k.block("a", id+"-b", more)))
				deletes := countRequests(t, http.MethodDelete, object)
				c.must("apply", "-auto-approve")
				deletes(1)
				if rows := c.rowsAt(k.resource + ".a"); len(rows) != 1 {
					t.Errorf("state holds %+v, want only the new object", rows)
				}
			})
		}
	})
}

// A new address names an object by UID and gives an `id` that isn't the object's
// own, while the same plan removes the object's old address. The delete can end
// before the create starts, so the plan refuses. Each way out that the error names
// works, and another object in the state stays untouched.
func TestAccAdoptUID_AWrongIDIsRefusedAtPlan(t *testing.T) {
	fakeOnly(t, "it counts deletes at the fake")
	t.Parallel()
	eachAdoptingKind(t, func(t *testing.T, k adoptingKind) {
		for _, way := range []string{"keep", "delete", "destroy"} {
			t.Run(way, func(t *testing.T) {
				t.Parallel()
				id := "acc-uid-wrong-" + k.name + "-" + way
				c := newCLIRun(t)
				c.destroyOnCleanup()
				other := k.block("other", id+"-other", "")
				c.write(other + k.block("a", id, ""))
				c.must("apply", "-auto-approve")
				uid, otherUID := fakeUID(t, k.collection+"/"+id), fakeUID(t, k.collection+"/"+id+"-other")
				deletes := countRequests(t, http.MethodDelete, k.collection+"/"+id)
				wrong := other + k.block("b", id+"-b", "  "+adoptLine(uid)+"\n")
				c.write(wrong)
				for _, args := range [][]string{{"plan"}, {"plan", "-parallelism=1"}, {"plan", "-refresh=false"}, {"apply", "-auto-approve"}, {"destroy", "-auto-approve"}} {
					out, code := c.runCode(args...)
					if code != 1 {
						t.Fatalf("terraform %v exited %d, want 1:\n%s", args, code, out)
					}
					mustSay(t, strings.Join(args, " "), out, "This plan would delete the object in `adopt_uid`", fmt.Sprintf("give the new address the `id` %q and the `create_token`", id),
						"remove `adopt_uid` from the new address", "run `terraform destroy -refresh=false`")
				}
				deletes(0)
				c.requireRow(k.resource+".a", uid, "after the refusals")

				switch way {
				case "keep":
					moved := strings.Replace(k.block("a", id, "  "+adoptLine(uid)+"\n"), `"a"`, `"b"`, 1)
					c.write(other + moved + fmt.Sprintf("moved {\n  from = %s.a\n  to = %s.b\n}\n", k.resource, k.resource))
					c.must("apply", "-auto-approve")
					deletes(0)
					c.requireRow(k.resource+".b", uid, "after the move")
				case "delete":
					c.write(other + k.block("b", id+"-b", ""))
					c.must("apply", "-auto-approve")
					deletes(1)
				case "destroy":
					c.must("destroy", "-auto-approve", "-refresh=false")
					deletes(1)
					requireNoManagedState(t, c)
					return
				}
				c.must("plan", "-detailed-exitcode")
				if now := fakeUID(t, k.collection+"/"+id+"-other"); now != otherUID {
					t.Errorf("the other object has the UID %q, want %q", now, otherUID)
				}
			})
		}
	})
}

// After a takeover, an old address keeps its own `adopt_uid` line. If a user
// copies it to a new address with another ID, the plan warns and goes on, as it
// did before.
func TestAccAdoptUID_ACopiedLeftoverLineWarns(t *testing.T) {
	fakeOnly(t, "it counts deletes at the fake")
	t.Parallel()
	k := adoptingKinds()[0]
	const id = "acc-uid-copied"
	c := newCLIRun(t)
	c.destroyOnCleanup()
	c.write(k.block("a", id, ""))
	c.must("apply", "-auto-approve")
	line := "  " + adoptLine(fakeUID(t, k.collection+"/"+id)) + "\n"
	c.write(k.block("a", id, line))
	c.must("apply", "-auto-approve")
	deletes := countRequests(t, http.MethodDelete, k.collection+"/"+id)
	c.write(k.block("b", id+"-b", line))
	mustSay(t, "the plan", c.must("plan"), "This plan deletes the object in `adopt_uid`")
	c.must("destroy", "-auto-approve")
	deletes(1)
	requireNoManagedState(t, c)
}

// A `removed` block with `destroy = false` keeps the object, so a new address
// may name it with any ID.
func TestAccAdoptUID_AForgottenAddressIsLeftAlone(t *testing.T) {
	fakeOnly(t, "it counts deletes at the fake")
	t.Parallel()
	k := adoptingKinds()[0]
	const id = "acc-uid-forgotten"
	c := newCLIRun(t)
	c.destroyOnCleanup()
	c.write(k.block("a", id, ""))
	c.must("apply", "-auto-approve")
	uid := fakeUID(t, k.collection+"/"+id)
	t.Cleanup(func() { deleteFakeFixture(t, k.collection+"/"+id) })
	deletes := countRequests(t, http.MethodDelete, k.collection+"/"+id)
	c.write(k.block("b", id+"-b", "  "+adoptLine(uid)+"\n") +
		fmt.Sprintf("removed {\n  from = %s.a\n  lifecycle {\n    destroy = false\n  }\n}\n", k.resource))
	c.must("apply", "-auto-approve")
	deletes(0)
	if now := fakeUID(t, k.collection+"/"+id); now != uid {
		t.Errorf("the forgotten object has the UID %q, want %q", now, uid)
	}
}

// The old address stays and gets another `id`, so the plan replaces it. The new
// address names the old object by UID, with an `id` that isn't the object's own.
func TestAccAdoptUID_AWrongIDBesideAReplacedAddress(t *testing.T) {
	fakeOnly(t, "it counts deletes at the fake")
	t.Parallel()
	eachAdoptingKind(t, func(t *testing.T, k adoptingKind) {
		for _, way := range []string{"keep", "delete", "destroy"} {
			t.Run(way, func(t *testing.T) {
				t.Parallel()
				id := "acc-uid-swap-" + k.name + "-" + way
				c := newCLIRun(t)
				c.destroyOnCleanup()
				other := k.block("other", id+"-other", "")
				c.write(other + k.block("a", id, ""))
				c.must("apply", "-auto-approve")
				uid, otherUID := fakeUID(t, k.collection+"/"+id), fakeUID(t, k.collection+"/"+id+"-other")
				deletes := countRequests(t, http.MethodDelete, k.collection+"/"+id)
				replaced := k.block("a", id+"-new", "")
				c.write(other + replaced + k.block("b", id+"-b", "  "+adoptLine(uid)+"\n"))
				for _, args := range [][]string{{"plan"}, {"plan", "-parallelism=1"}, {"plan", "-refresh=false"}, {"apply", "-auto-approve"}} {
					out, code := c.runCode(args...)
					if code != 1 {
						t.Fatalf("terraform %v exited %d, want 1:\n%s", args, code, out)
					}
					mustSay(t, strings.Join(args, " "), out, "This plan would delete the object in `adopt_uid`", "This plan replaces the",
						fmt.Sprintf("give the new address the `id` %q and the `create_token`", id), "give the resource block at the old address another name",
						"remove `adopt_uid` from the new address", "run `terraform destroy -refresh=false`")
				}
				deletes(0)
				c.requireRow(k.resource+".a", uid, "after the refusals")

				switch way {
				case "keep":
					kept := strings.Replace(k.block("a", id, "  "+adoptLine(uid)+"\n"), `"a"`, `"b"`, 1)
					renamed := strings.Replace(replaced, `"a"`, `"c"`, 1)
					c.write(other + kept + renamed + fmt.Sprintf("moved {\n  from = %s.a\n  to = %s.b\n}\n", k.resource, k.resource))
					c.must("apply", "-auto-approve")
					deletes(0)
					c.requireRow(k.resource+".b", uid, "after the move")
				case "delete":
					c.write(other + replaced + k.block("b", id+"-b", ""))
					c.must("apply", "-auto-approve")
					deletes(1)
				case "destroy":
					c.must("destroy", "-auto-approve", "-refresh=false")
					deletes(1)
					requireNoManagedState(t, c)
					return
				}
				c.must("plan", "-detailed-exitcode")
				if now := fakeUID(t, k.collection+"/"+id+"-other"); now != otherUID {
					t.Errorf("the other object has the UID %q, want %q", now, otherUID)
				}
			})
		}
	})
}

// A replacement that the command asks for counts too. Without a new address that
// names the object, it goes through.
func TestAccAdoptUID_AWrongIDBesideAReplaceOption(t *testing.T) {
	fakeOnly(t, "it counts deletes at the fake")
	t.Parallel()
	k := adoptingKinds()[0]
	const id = "acc-uid-replace-option"
	c := newCLIRun(t)
	c.destroyOnCleanup()
	c.write(k.block("a", id, ""))
	c.must("apply", "-auto-approve")
	uid := fakeUID(t, k.collection+"/"+id)
	deletes := countRequests(t, http.MethodDelete, k.collection+"/"+id)
	replace := []string{"apply", "-auto-approve", "-replace=" + k.resource + ".a"}
	c.write(k.block("a", id, "") + k.block("b", id+"-b", "  "+adoptLine(uid)+"\n"))
	out, code := c.runCode(replace...)
	if code != 1 {
		t.Fatalf("the replacement exited %d, want 1:\n%s", code, out)
	}
	mustSay(t, "the replacement", out, "This plan would delete the object in `adopt_uid`", "This plan replaces the")
	deletes(0)
	c.write(k.block("a", id, ""))
	c.must(replace...)
	deletes(1)
}
