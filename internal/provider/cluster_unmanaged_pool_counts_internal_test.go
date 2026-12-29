package provider

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestClusterCreateRecordsUnmanagedPoolCountsBeforeRefresh(t *testing.T) {
	run, fixture := newSavedClusterRun(t, "1.4.0")
	fixture.setGPU(1)
	null := tftypes.NewValue(run.obj, nil)
	made := run.apply(t.Context(), null, run.plan(null, nil))
	if errs := diagnosticErrors(made.diags); len(errs) != 0 {
		t.Fatal(errs)
	}
	_, refreshed := run.read(made.state, made.private)
	checkUnmanagedPoolEvidence(t, made.private, `{"gpu":1}`)
	checkUnmanagedPoolEvidence(t, refreshed, `{"gpu":1}`)
}

func TestLegacyAdoptedPoolPlanRefusesConcurrentShrinkToZero(t *testing.T) {
	t.Run("absent pool", func(t *testing.T) { checkLegacyAdoptedPoolShrink(t, false) })
	t.Run("empty pool", func(t *testing.T) { checkLegacyAdoptedPoolShrink(t, true) })
}

func checkLegacyAdoptedPoolShrink(t *testing.T, empty bool) {
	t.Helper()
	run, fixture, prior, plan := planExistingUnmanagedPoolGrowth(t)
	// Keep the other plan evidence, as in a plan saved before the count record.
	plan.private = withoutUnmanagedPoolEvidence(t, plan.private)
	fixture.defaultGPU = empty
	fixture.setGPU(0)
	checkMissingPoolEvidenceRefusal(t, run.apply(t.Context(), prior, plan), fixture)
}

func TestV010AdoptedPoolPlanWithoutRefreshRefusesConcurrentShrink(t *testing.T) {
	t.Run("absent pool", func(t *testing.T) { checkV010AdoptedPoolShrink(t, false) })
	t.Run("empty pool", func(t *testing.T) { checkV010AdoptedPoolShrink(t, true) })
}

func checkV010AdoptedPoolShrink(t *testing.T, empty bool) {
	t.Helper()
	run, fixture, prior, private := v010AdoptedPool(t)
	plan := run.plan(prior, private)
	checkUnmanagedPoolEvidence(t, plan.private, "")
	fixture.defaultGPU = empty
	fixture.setGPU(0)
	checkMissingPoolEvidenceRefusal(t, run.apply(t.Context(), prior, plan), fixture)
}

func TestV010AdoptedPoolPlanAfterRefreshGrows(t *testing.T) {
	run, fixture, prior, private := v010AdoptedPool(t)
	prior, private = run.read(prior, private)
	plan := run.plan(prior, private)
	checkUnmanagedPoolEvidence(t, plan.private, `{"gpu":1}`)
	checkSavedPoolApply(t, plan, run.apply(t.Context(), prior, plan), fixture, 1)
}

func TestAdoptedPoolPlanWithRefreshDisabledKeepsMissingEvidence(t *testing.T) {
	run, fixture := newSavedClusterRun(t, "1.4.0")
	prior, private := createSavedCluster(t, run)
	private = withoutUnmanagedPoolEvidence(t, private)
	run.config = withValues(t, run.config, map[string]tftypes.Value{nameNodePool: savedClusterPools(2, 2)})

	// Core's -refresh=false path passes the stored state and private data
	// directly to PlanResourceChange, with no ReadResource call.
	plan := run.plan(prior, private)
	checkUnmanagedPoolEvidence(t, plan.private, "")
	checkMissingPoolEvidenceRefusal(t, run.apply(t.Context(), prior, plan), fixture)

	prior, private = run.read(prior, private)
	plan = run.plan(prior, private)
	checkUnmanagedPoolEvidence(t, plan.private, `{}`)
	checkSavedPoolApply(t, plan, run.apply(t.Context(), prior, plan), fixture, 1)
}

func TestAdoptedPoolPlanWithoutEvidenceAllowsSatisfiedTarget(t *testing.T) {
	run, fixture, prior, plan := planExistingUnmanagedPoolGrowth(t)
	plan.private = withoutUnmanagedPoolEvidence(t, plan.private)
	fixture.setGPU(2)
	checkSavedPoolApply(t, plan, run.apply(t.Context(), prior, plan), fixture, 0)
}

func TestAdoptedPoolPlanWithoutEvidenceRechecksAtWritePermit(t *testing.T) {
	run, fixture, prior, plan := planExistingUnmanagedPoolGrowth(t)
	fixture.setGPU(2)
	run.config = withValues(t, run.config, map[string]tftypes.Value{nameDescription: str("planned")})
	plan = run.plan(prior, withoutUnmanagedPoolEvidence(t, plan.private))
	checked := false
	fixture.platform.setAnswer(func(req *http.Request, body map[string]any) {
		if req.Context().Value(clusterMetadataPatchKey{}) != nil {
			checked = true
			fixture.setGPU(0)
			body["nodePools"] = []any{map[string]any{"id": "workers", "nodeCount": 2}}
			body["nodeCount"] = 2
		}
	})
	checkMissingPoolEvidenceRefusal(t, run.apply(t.Context(), prior, plan), fixture)
	if !checked {
		t.Error("apply did not reach the metadata write permit")
	}
}

func v010AdoptedPool(t *testing.T) (*protocolRun, *savedClusterFixture, tftypes.Value, []byte) {
	t.Helper()
	run, fixture := newVersionedSavedClusterRun(t)
	fixture.platform.settle()
	fixture.platform.setField("selfLink", identityPath)
	fixture.platform.setField("uid", identityHeld)
	fixture.platform.setField("displayName", "old")
	fixture.setGPU(1)
	run.config = withValues(t, run.config, map[string]tftypes.Value{
		"project": str("test"), nameDisplayName: str("old"),
		nameNodePool: savedClusterPools(2, 2),
	})
	prior := withValues(t, legacyPoolRow(t, run, verRef(1), 2), map[string]tftypes.Value{nameDescription: str("base")})
	return run, fixture, prior, legacyUID(t, identityHeld)
}

func unmanagedPoolPrivateKeys(t *testing.T, private []byte) map[string][]byte {
	t.Helper()
	var keys map[string][]byte
	if err := json.Unmarshal(private, &keys); err != nil {
		t.Fatal(err)
	}
	return keys
}

func withoutUnmanagedPoolEvidence(t *testing.T, private []byte) []byte {
	t.Helper()
	keys := unmanagedPoolPrivateKeys(t, private)
	delete(keys, clusterUnmanagedPoolCountsKey.name)
	result, err := json.Marshal(keys)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func checkUnmanagedPoolEvidence(t *testing.T, private []byte, want string) {
	t.Helper()
	got := string(unmanagedPoolPrivateKeys(t, private)[clusterUnmanagedPoolCountsKey.name])
	if got != want {
		t.Errorf("saved unmanaged pool evidence = %q, want %q", got, want)
	}
}

func checkMissingPoolEvidenceRefusal(t *testing.T, got applied, fixture *savedClusterFixture) {
	t.Helper()
	checkStaleSavedGPUPlan(t, got, fixture)
	errs := diagnosticErrors(got.diags)
	if len(errs) != 1 || !strings.Contains(errs[0], "Plan again once the cluster is `active`") || !strings.Contains(errs[0], "-refresh=false") {
		t.Errorf("expected refresh-enabled planning advice, got %v", errs)
	}
	if fixture.gpu != 0 || fixture.upgrades != 0 {
		t.Errorf("expected zero GPU nodes and no upgrade, got gpu=%d upgrades=%d", fixture.gpu, fixture.upgrades)
	}
}
