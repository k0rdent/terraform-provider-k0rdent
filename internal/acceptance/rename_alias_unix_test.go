//go:build unix

package acceptance

import (
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// TestAccExplicitCreate_RenameAcrossProvidersEndsWithOneObject checks both
// orders of a rename across provider configurations. The two processes can't
// coordinate the claim and delete. If the claim finishes first, the next apply
// recreates the deleted object. If the delete finishes first, the same apply
// recreates it.
func TestAccExplicitCreate_RenameAcrossProvidersEndsWithOneObject(t *testing.T) {
	fakeOnly(t, "it orders requests in front of the fake")
	t.Parallel()
	eachAdoptingKind(t, func(t *testing.T, k adoptingKind) {
		for name, edit := range map[string]string{"claim-first": "", "claim-first-edited": renamedField} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				deletedAfterTheClaim(t, k, "acc-alias-"+k.name+"-"+name, edit)
			})
		}
		t.Run("delete-first", func(t *testing.T) {
			t.Parallel()
			createdAfterTheDelete(t, k, "acc-alias-"+k.name+"-delete-first")
		})
	})
}

// deletedAfterTheClaim makes the old address wait until the new one has its row.
// The next apply creates the object again, and sends nothing else.
func deletedAfterTheClaim(t *testing.T, k adoptingKind, id, edit string) {
	t.Helper()
	r := startAliasRename(t, k, id, inAlias+edit, []string{oldAddressWaits(k, 1)}, []string{oldAddressWaits(k, 0), saysClaimed(k)})
	end := r.apply(t, orderGates{}, "rename.tfplan")
	end.ended(t, wantedEnd{b: []heldRow{{uid: r.uid}}, sent: append(r.claims(edit), r.deletes())})
	r.keepsTheOther(t, "the rename")
	r.c.step("the next plan", 2, "1 to add, 0 to change, 0 to destroy", "plan", "-detailed-exitcode")
	r.order.sentNothing("the next plan")
	end.recovers(t, r.creates())
	end.settled(t)
	r.keepsTheOther(t, "the next apply")
}

// createdAfterTheDelete makes the new address wait until the object is gone. It
// then creates the object again, and the next apply has nothing to send.
func createdAfterTheDelete(t *testing.T, k adoptingKind, id string) {
	t.Helper()
	r := startAliasRename(t, k, id, inAlias+afterTheDelete, nil, []string{newAddressWaits()})
	end := r.apply(t, orderGates{goneFirst: true}, "rename.tfplan")
	end.ended(t, end.deleteWasFinished(t))
	r.keepsTheOther(t, "the rename")
	end.recovers(t)
	end.settled(t)
	r.keepsTheOther(t, "the next apply")
}

// aliasRename has an object of another kind in the same state, which has to stay
// as it is.
type aliasRename struct {
	rename
	other string // Its path on the platform.
	was   map[string]any
}

// startAliasRename plans a move to address b under the second provider
// configuration. before and after are the blocks beside it.
func startAliasRename(t *testing.T, k adoptingKind, id, extra string, before, after []string) aliasRename {
	t.Helper()
	other := adoptingKinds()[0]
	if other.name == k.name {
		other = adoptingKinds()[1]
	}
	beside := other.block("beside", id+"-beside", "")
	c := newCLIRun(t)
	r := aliasRename{rename: startRename(t, c, k, id, "", append(before, beside)...), other: other.collection + "/" + id + "-beside"}
	awaitSettled(t, r.other)
	address := other.resource + ".beside"
	if want := map[string][]heldRow{address: {{uid: c.holds(address, r.other)}}}; !maps.EqualFunc(r.beside, want, slices.Equal) {
		t.Fatalf("state holds %+v beside the object, want %+v", r.beside, want)
	}
	r.was = platformRow(t, r.other)

	writeAliased(c, append(after, beside, k.block("b", id, extra))...)
	plan := c.must("plan", "-out=rename.tfplan")
	r.order.sentNothing("the plan of the rename")
	mustSay(t, "the plan", plan, k.resource+".a will be destroyed", k.resource+".b will be created",
		"at another address, also under another provider alias, don't apply it. The apply can delete",
		"Add a `moved` block from that address to this one, and plan again", "if the next plan still destroys or replaces it", "If another address keeps the",
		"The section \"Two addresses for one object\" of the guide \"Known limitations\" has the steps")
	if strings.Contains(plan, ".beside will be") {
		t.Errorf("the plan changes the object beside it:\n%s", plan)
	}
	return r
}

func (r aliasRename) keepsTheOther(t *testing.T, step string) {
	t.Helper()
	if now := platformRow(t, r.other); !reflect.DeepEqual(now, r.was) {
		t.Errorf("%s changed the object beside it from %v to %v", step, r.was, now)
	}
}
