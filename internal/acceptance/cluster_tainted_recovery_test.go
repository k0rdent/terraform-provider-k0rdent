package acceptance

import "testing"

func failedTaintedCluster(t *testing.T, name, lifecycle string) *builtCluster {
	t.Helper()
	fakeOnly(t, "it changes the cluster's state between plan and apply")
	b := newBuiltCluster(t, name)
	b.failAfter(0)
	b.editFirst(func(_, _ map[string]any) {})
	b.write(createOutcomeConfig(name, "", lifecycle))
	if out, code := b.runCode("apply", "-auto-approve"); code != 1 {
		t.Fatalf("the create exited %d, want 1:\n%s", code, out)
	}
	b.uid = assertCreateOutcome(t, b.cliRun, name, "failed", true)
	return b
}

func TestAccCluster_TaintedReplacementKeepsRecoveredCluster(t *testing.T) {
	t.Parallel()
	b := failedTaintedCluster(t, "acc-tainted-recovers", "")
	mustSay(t, "the saved replacement plan", b.must("plan", "-out=replace.tfplan"), "1 to add, 0 to change, 1 to destroy")
	b.failAfter(neverFails)
	out, code := b.runCode("apply", "replace.tfplan")
	if got := b.deletes.Load(); got != 0 || code != 1 {
		t.Fatalf("saved apply exited %d and sent %d deletes, want exit 1 and no deletes:\n%s", code, got, out)
	}
	mustSay(t, "the saved replacement apply", out, "changed since the plan")
	b.requireNoDelete(out)
	assertClusterInstance(t, b.cliRun, b.uid, "failed", true)
	b.must("untaint", clusterAddr)
	b.requireNoDelete(b.must("apply", "-auto-approve"))
	assertClusterInstance(t, b.cliRun, b.uid, "active", false)
	b.must("destroy", "-auto-approve")
}
