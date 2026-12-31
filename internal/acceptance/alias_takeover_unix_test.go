//go:build unix

package acceptance

import "testing"

func TestAccAlias_TakeoverPreservesClaimedObject(t *testing.T) {
	fakeOnly(t, "it orders a takeover and a delete against the fake")
	t.Parallel()
	k := adoptingKinds()[0]
	t.Run("claimed", func(t *testing.T) {
		r := startAliasRename(t, k, "acc-alias-takeover-claimed", inAlias+renamedField,
			[]string{oldAddressWaits(k, 1)}, []string{oldAddressWaits(k, 0), saysClaimed(k)})
		end := r.apply(t, orderGates{}, "rename.tfplan")
		end.ended(t, r.claimWasFinished(r.claims(renamedField)))
		end.settled(t)
	})
	t.Run("claim-in-progress", func(t *testing.T) {
		r := startAliasRename(t, k, "acc-alias-takeover-pending", inAlias+renamedField,
			[]string{oldAddressWaits(k, 1)}, []string{oldAddressWaits(k, 0)})
		end := r.apply(t, orderGates{claims: r.patches, deleteWaits: true}, "rename.tfplan")
		end.ended(t, r.claimWasFinished(r.claims(renamedField)))
		end.settled(t)
	})
	t.Run("delete-timeout", func(t *testing.T) {
		id := "acc-alias-takeover-timeout"
		const limit = "  timeouts { delete = \"1s\" }\n"
		r := startRename(t, newCLIRun(t), k, id, limit, oldAddressWaits(k, 1))
		writeAliased(r.c, k.block("b", id, inAlias+renamedField), oldAddressWaits(k, 0))
		end := r.apply(t, orderGates{claims: r.patches}, "-auto-approve")
		end.ended(t, r.claimWasUnderWay(r.claims(renamedField)))

		out, code := r.c.runCode("apply", "-auto-approve")
		if code != 1 {
			t.Errorf("retry exited %d, want 1:\n%s", code, out)
		}
		mustSay(t, "retry", out, "A move across provider aliases stopped", "terraform state rm '<old address>'")
		r.order.sentNothing("retry")
		r.c.holds(k.resource+".a", r.object())
		r.c.holds(k.resource+".b", r.object())

		r.c.must("plan", "-destroy")
		r.order.sentNothing("destroy plan")
		r.c.must("state", "rm", k.resource+".a")
		r.c.must("destroy", "-auto-approve")
		requireNoManagedState(t, r.c)
		awaitFakeGone(t, r.object())
	})
}
