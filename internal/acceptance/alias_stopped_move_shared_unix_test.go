//go:build unix

package acceptance

import (
	"strings"
	"testing"
)

func TestAccAliasStoppedMove_SharedRowsExplainRecovery(t *testing.T) {
	fakeOnly(t, "it orders a takeover and a delete against the fake")
	t.Parallel()
	k := adoptingKinds()[0]
	const id = "acc-stopped-shared-rows"
	const limit = "  timeouts { delete = \"1s\" }\n"
	r := startRename(t, newCLIRun(t), k, id, limit, oldAddressWaits(k, 1))
	second := k.block("b", id, inAlias+renamedField)
	writeAliased(r.c, second, oldAddressWaits(k, 0))
	end := r.apply(t, orderGates{claims: r.patches}, "-auto-approve")
	end.ended(t, r.claimWasUnderWay(r.claims(renamedField)))

	first := k.block("a", id, renamedField+limit)
	writeAliased(r.c, first, second)
	out := r.c.must("apply", "-auto-approve")
	r.order.sentNothing("applying with both rows")
	mustSay(t, "apply with both rows", out, "Two provider aliases still hold the same object", "terraform state rm")
	if _, marked := r.c.privateState(k.resource + ".a")["alias_move_stopped"]; !marked {
		t.Error("the apply cleared the stopped move while another alias still held the object")
	}
	for _, addr := range []string{k.resource + ".a", k.resource + ".b"} {
		if uid := r.c.holds(addr, r.object()); uid != r.uid {
			t.Errorf("%s holds %s, want %s", addr, uid, r.uid)
		}
	}

	writeAliased(r.c, first)
	r.c.must("state", "rm", k.resource+".b")
	out = r.c.must("apply", "-auto-approve")
	r.order.sentNothing("resolving the stopped move after removing the other row")
	if strings.Contains(out, "Two provider aliases still hold") {
		t.Errorf("a single row still warned as shared:\n%s", out)
	}
	if _, marked := r.c.privateState(k.resource + ".a")["alias_move_stopped"]; marked {
		t.Error("the only remaining row still records the stopped move")
	}
	r.c.must("destroy", "-auto-approve")
	requireNoManagedState(t, r.c)
	awaitFakeGone(t, r.object())
}
