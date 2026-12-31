//go:build unix

package acceptance

import (
	"net/http"
	"slices"
	"strings"
	"testing"
)

// The new address names the object by UID, but gives an `id` that's free or that
// another object has. Its create ends before the old address's delete starts.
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
				writeAliased(r.c, k.block("b", id+"-b", "  "+adoptLine(r.uid)+"\n"), oldAddressWaits(k, 0))
				r.c.must("plan", "-out=rename.tfplan")
				end := r.apply(t, orderGates{claimFails: true, claims: func(*http.Request) bool { return false }}, "rename.tfplan")
				if end.code != 1 || end.live != r.uid || slices.Contains(end.sent, r.deletes()) {
					t.Fatalf("the apply exited %d with uid %q on the platform and the writes %q, want 1, %q and no delete:\n%s",
						end.code, end.live, end.sent, r.uid, end.out)
				}
				mustSay(t, "the apply", end.out, "is moving to another address", "that create failed or ended without taking it over", "Nothing was deleted")
				r.c.requireRow(k.resource+".a", r.uid, "after the refusal")
				r.c.must("destroy", "-auto-approve")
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
