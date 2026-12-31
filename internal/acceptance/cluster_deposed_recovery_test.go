package acceptance

import "testing"

func TestAccCluster_CreateBeforeDestroyKeepsRecoveredCluster(t *testing.T) {
	t.Parallel()
	b, name := clusterWithDeposedCopy(t, "acc-deposed-recovers")
	b.must("state", "rm", clusterAddr)
	b.must("import", clusterAddr, name)
	b.requireKept(b.must("apply", "-auto-approve"))
	b.must("destroy", "-auto-approve")
}

func clusterWithDeposedCopy(t *testing.T, id string) (*builtCluster, string) {
	t.Helper()
	b := failedTaintedCluster(t, id, replacesLast)
	name := id + "-new"
	t.Cleanup(func() { cancelAndRemoveFromFake(t, name) })
	b.write(createOutcomeConfig(name, "", replacesLast))
	mustSay(t, "the saved replacement plan", b.must("plan", "-out=replace.tfplan"), "1 to add, 0 to change, 1 to destroy", "create replacement and then destroy")
	b.failAfter(neverFails)
	out, code := b.runCode("apply", "replace.tfplan")
	if got := b.deletes.Load(); got != 0 || code != 1 {
		t.Fatalf("saved apply exited %d and sent %d cluster deletes, want exit 1 and no cluster deletes:\n%s", code, got, out)
	}
	mustSay(t, "the saved replacement apply", out, "changed since the plan")
	b.requireNoDelete(out)
	rows := b.rowsAt(clusterAddr)
	if len(rows) != 2 || !rows[1].deposed || rows[1].uid != b.uid || rows[0].deposed || rows[0].uid != fakeUID(t, clusterAPIPath(name)) {
		t.Fatalf("refused replacement saved %v, want the replacement and the original deposed row", rows)
	}
	return b, name
}
