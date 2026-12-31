//go:build unix

package acceptance

import (
	"fmt"
	"strings"
	"testing"
)

func TestAccAliasStoppedMove_ReplacementClearsDeposedRow(t *testing.T) {
	fakeOnly(t, "it fails a takeover against the fake")
	t.Parallel()
	for _, mode := range []string{"changed-id", "forced", "saved"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			checkStoppedMoveReplacement(t, mode)
		})
	}
}

func checkStoppedMoveReplacement(t *testing.T, mode string) {
	t.Helper()
	const createFirst = "  lifecycle {\n    create_before_destroy = true\n  }\n"
	r := stoppedAliasRename(t, "acc-stopped-replacement-"+mode)
	addr := r.k.resource + ".b"
	newID := r.id + "-new"
	block := r.k.block("b", newID, inAlias+createFirst)
	if mode == "forced" {
		block = fmt.Sprintf("resource %q \"b\" {\n%s%s%s}\n", r.k.resource, inAlias, createFirst, r.k.fields)
	}
	writeAliased(r.c, block, aliasRenameMovedBlock(r.k.resource))
	r.c.must("plan", "-destroy")
	switch mode {
	case "saved":
		r.c.must("plan", "-out=replace.tfplan")
		out, code := r.c.runCode("apply", "replace.tfplan")
		if code != 1 {
			t.Fatalf("saved replacement exited %d, want exit 1 without a fresh count:\n%s", code, out)
		}
		mustSay(t, "saved replacement", out, "A move across provider aliases stopped", "run terraform apply with refresh")
		if rows := r.c.heldRows()[addr]; len(rows) != 2 {
			t.Fatalf("saved replacement did not keep the deposed copy: %v", rows)
		}
		if writes := r.order.take(); len(writes) != 1 || writes[0] != r.creates() {
			t.Errorf("saved replacement sent %v, want only the create", writes)
		}
		r.c.must("apply", "-auto-approve")
	case "forced":
		if plan := r.c.must("plan"); strings.Contains(plan, "must be replaced") {
			t.Fatalf("the configuration alone requires replacement:\n%s", plan)
		}
		r.c.must("apply", "-auto-approve", "-replace="+addr)
		newID = r.c.cliInstance(addr).Attributes.ID
	default:
		r.c.must("apply", "-auto-approve")
	}
	newObject := r.k.collection + "/" + newID
	uid := r.c.holds(addr, newObject)
	if rows := r.c.heldRows(); len(rows) != 1 || len(rows[addr]) != 1 || rows[addr][0].deposed || uid == r.uid {
		t.Fatalf("replacement left %v, want only the new current row at %s", rows, addr)
	}
	awaitFakeGone(t, r.object())
	r.c.must("destroy", "-auto-approve")
	requireNoManagedState(t, r.c)
	awaitFakeGone(t, newObject)
}

func TestAccAliasStoppedMove_TargetedReplacementPreservesSharedObject(t *testing.T) {
	fakeOnly(t, "it orders a takeover and a delete against the fake")
	t.Parallel()
	k := adoptingKinds()[0]
	const id = "acc-stopped-targeted-replacement"
	const limit = "  timeouts { delete = \"1s\" }\n"
	const createFirst = "  lifecycle {\n    create_before_destroy = true\n  }\n"
	r := startRename(t, newCLIRun(t), k, id, limit, oldAddressWaits(k, 1))
	second := k.block("b", id, inAlias+renamedField)
	writeAliased(r.c, second, oldAddressWaits(k, 0))
	end := r.apply(t, orderGates{claims: r.patches}, "-auto-approve")
	end.ended(t, r.claimWasUnderWay(r.claims(renamedField)))

	newID := id + "-new"
	first := k.block("a", newID, createFirst)
	writeAliased(r.c, first, second)
	out, code := r.c.runCode("apply", "-auto-approve", "-target="+k.resource+".a")
	if code != 1 {
		t.Fatalf("targeted replacement exited %d, want a refused delete:\n%s", code, out)
	}
	mustSay(t, "targeted replacement", out, "A move across provider aliases stopped", "old copy stays in state")
	if writes := r.order.take(); len(writes) != 1 || writes[0] != r.creates() {
		t.Errorf("targeted replacement sent %v, want only the create", writes)
	}
	if rows := r.c.heldRows()[k.resource+".a"]; len(rows) != 2 {
		t.Fatalf("targeted replacement did not keep the deposed copy: %v", rows)
	}
	if got := r.c.holds(k.resource+".b", r.object()); got != r.uid {
		t.Fatalf("the held object changed UID from %s to %s", r.uid, got)
	}

	// If the keeper was taken out of state, importing it gives the deposed
	// copy somewhere to leave the object without risking a delete.
	writeAliased(r.c, first)
	r.c.must("state", "rm", k.resource+".b")
	out, code = r.c.runCode("apply", "-auto-approve")
	if code != 1 {
		t.Fatalf("uncertain cleanup exited %d, want a refused delete:\n%s", code, out)
	}
	mustSay(t, "uncertain cleanup", out, "terraform import '<new address>' '<import ID>'")
	r.order.sentNothing("refusing cleanup with an uncertain owner")
	writeAliased(r.c, first, second)
	r.c.must("import", k.resource+".b", id)
	r.c.must("apply", "-auto-approve")
	r.order.sentNothing("retiring the deposed copy with a known keeper")
	if rows := r.c.heldRows()[k.resource+".a"]; len(rows) != 1 || rows[0].deposed {
		t.Fatalf("apply left %v, want only the replacement", rows)
	}
	if got := r.c.holds(k.resource+".b", r.object()); got != r.uid {
		t.Fatalf("retiring the deposed copy changed the held UID from %s to %s", r.uid, got)
	}
	r.c.must("destroy", "-auto-approve")
	requireNoManagedState(t, r.c)
	awaitFakeGone(t, r.object())
	awaitFakeGone(t, k.collection+"/"+newID)
}

func stoppedAliasRename(t *testing.T, id string) rename {
	t.Helper()
	k := adoptingKinds()[0]
	r := startRename(t, newCLIRun(t), k, id, "", oldAddressWaits(k, 1))
	writeAliased(r.c, k.block("b", id, inAlias+renamedField), oldAddressWaits(k, 0))
	end := r.apply(t, orderGates{claims: r.patches, claimFails: true}, "-auto-approve")
	end.ended(t, wantedEnd{
		code: 1, a: []heldRow{{uid: r.uid}}, live: r.uid, sent: []string{r.claims(renamedField)[0] + " answered 0"},
		says: []string{"that create failed or ended without taking it over", "Nothing was deleted, and the row stays in state"},
	})
	if _, marked := r.c.privateState(k.resource + ".a")["alias_move_stopped"]; !marked {
		t.Fatal("the refused delete did not leave a stopped move in state")
	}
	return r
}

func aliasRenameMovedBlock(kind string) string {
	return fmt.Sprintf("moved {\n  from = %[1]s.a\n  to = %[1]s.b\n}\n", kind)
}
