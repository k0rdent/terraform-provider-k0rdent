package provider

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestClusterCreateRecordsUnmanagedPoolCountsBeforeRefresh(t *testing.T) {
	run, fixture := newSavedClusterRun(t)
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
	run, fixture := newSavedClusterRun(t)
	prior, private := createSavedCluster(t, run)
	private = withoutUnmanagedPoolEvidence(t, private)
	prior = withValues(t, prior, map[string]tftypes.Value{nameNodeCount: tftypes.NewValue(tftypes.Number, nil)})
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

// A state from v0.1.0 has no count for the GPU pool, only the total. The apply
// may grow the pool while that total still holds, and never shrink it.
func TestV010AdoptedPoolPlanWithoutRefresh(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		live, workers, want, total int
		atPermit                   int
		omitted                    bool
		state, refusal             string
	}{
		{name: "grows", live: 1, want: 2},
		{name: "grows an empty pool", want: 2, total: 2},
		{name: "already there", live: 2, want: 2},
		{name: "would shrink", live: 3, want: 2, total: 5, refusal: "which removes nodes"},
		{name: "resized by somebody else", live: 2, want: 3, refusal: "no starting count"},
		{name: "own pool resized by somebody else", live: 1, workers: 4, want: 2},
		{name: "resized before the write", live: 1, want: 3, atPermit: 2, refusal: "changed since the plan"},
		{name: "left out of the answer", live: 1, want: 2, omitted: true, refusal: "no starting count"},
		{name: "state from a create", live: 1, want: 2, state: creatingState, refusal: "no starting count"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run, fixture, prior, private := v010AdoptedPool(t)
			changes := map[string]tftypes.Value{}
			if tc.total != 0 {
				changes[nameNodeCount] = tftypes.NewValue(tftypes.Number, tc.total)
			}
			if tc.state != "" {
				changes[nameState] = str(tc.state)
			}
			prior = withValues(t, prior, changes)
			run.config = withValues(t, run.config, map[string]tftypes.Value{nameNodePool: savedClusterPools(2, tc.want)})
			plan := run.plan(prior, private)
			checkUnmanagedPoolEvidence(t, plan.private, "")
			if tc.workers != 0 {
				fixture.workers = tc.workers
			}
			fixture.setGPU(tc.live)
			fixture.gpuAtPermit = tc.atPermit
			if tc.omitted {
				fixture.platform.setAnswer(func(_ *http.Request, body map[string]any) {
					body["nodePools"] = []any{map[string]any{"id": "workers", "nodeCount": fixture.workers}}
					body["nodeCount"] = fixture.workers + fixture.gpu
				})
			}
			workers := fixture.workers
			errs := diagnosticErrors(run.apply(t.Context(), prior, plan).diags)
			if fixture.workers != workers {
				t.Errorf("the apply left %d workers, want the %d from before it", fixture.workers, workers)
			}
			if tc.refusal == "" {
				if len(errs) != 0 || fixture.gpu != tc.want {
					t.Errorf("the pool has %d nodes, want %d: %v", fixture.gpu, tc.want, errs)
				}
				return
			}
			if len(errs) != 1 || !strings.Contains(errs[0], tc.refusal) || len(fixture.sent) != 0 {
				t.Errorf("sent %v with errors %v, want nothing sent and %q", fixture.sent, errs, tc.refusal)
			}
		})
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
	prior := withValues(t, legacyPoolRow(t, run, verRef(1), 2), map[string]tftypes.Value{
		nameDescription: str("base"),
		// v0.1.0 saved the total of every pool: 2 workers and 1 GPU node.
		nameNodeCount: tftypes.NewValue(tftypes.Number, 3),
	})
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
