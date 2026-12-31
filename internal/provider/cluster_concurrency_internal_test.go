package provider

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

type savedClusterCase struct {
	name                string
	planned, live, want string
	scale, stale, held  bool
}

func TestConcurrentClusterSavedPlanBases(t *testing.T) {
	for _, tc := range []savedClusterCase{
		{name: "overlapping metadata", planned: "planned", live: "outside", stale: true},
		{name: "disjoint metadata while scaling", live: "outside", want: "outside", scale: true},
		{name: "description while a scale is held", planned: "planned", want: "planned", held: true},
		{name: "overlapping scale", scale: true, stale: true},
	} {
		t.Run(tc.name, tc.check)
	}
}

type savedPoolMembershipCase struct {
	name              string
	prior, plan, live int
	atPermit          bool
	satisfied         bool
}

func TestConcurrentClusterSavedPoolMembership(t *testing.T) {
	for _, tc := range []savedPoolMembershipCase{
		{name: "added before admission", plan: 2, live: 5},
		{name: "added at the intended count", plan: 2, live: 2, satisfied: true},
		{name: "added after the scale base", plan: 2, live: 1, atPermit: true},
		{name: "reached the intended count at the permit", plan: 2, live: 2, atPermit: true, satisfied: true},
		{name: "removed after a concurrent resize", prior: 2, live: 5},
		{name: "removed after a concurrent resize at the permit", prior: 2, live: 5, atPermit: true},
	} {
		t.Run(tc.name, tc.check)
	}
	t.Run("shrink after this apply adds the pool", checkSavedPoolGrowthThenShrink)
}

func TestConcurrentClusterKeepsOtherGrowthWhenAnAddedPoolReachesTarget(t *testing.T) {
	run, fixture := newSavedClusterRun(t)
	prior, private := createSavedCluster(t, run)
	run.config = withValues(t, run.config, map[string]tftypes.Value{nameNodePool: savedClusterPools(3, 2)})
	plan := run.plan(prior, private)
	fixture.gpuAtPermit = 2
	checkSavedPoolApply(t, plan, run.apply(t.Context(), prior, plan), fixture, 1)
	if fixture.workers != 3 {
		t.Fatalf("workers = %d, want 3", fixture.workers)
	}
}

func (tc savedPoolMembershipCase) check(t *testing.T) {
	t.Helper()
	run, fixture := newSavedClusterRun(t)
	fixture.setGPU(tc.prior)
	priorPools := savedClusterPools(2, tc.prior)
	run.config = withValues(t, run.config, map[string]tftypes.Value{nameNodePool: priorPools})
	prior, private := createSavedCluster(t, run)
	if pools := recoveryValue(t, prior, nameNodePool); !pools.Equal(priorPools) {
		t.Fatalf("unexpected saved pool base: %s", pools)
	}
	changes := map[string]tftypes.Value{nameNodePool: savedClusterPools(2, tc.plan)}
	if tc.prior != 0 {
		changes[nameDescription] = str("drop gpu")
	}
	run.config = withValues(t, run.config, changes)
	plan := run.plan(prior, private)
	if tc.atPermit {
		fixture.gpuAtPermit = tc.live
	} else {
		fixture.setGPU(tc.live)
	}
	got := run.apply(t.Context(), prior, plan)
	if tc.satisfied {
		checkSavedPoolApply(t, plan, got, fixture, 0)
	} else {
		checkStaleSavedGPUPlan(t, got, fixture)
	}
	if tc.atPermit && fixture.gpuAtPermit != 0 {
		t.Error("apply did not reach the write permit")
	}
}

func checkStaleSavedGPUPlan(t *testing.T, got applied, fixture *savedClusterFixture) {
	t.Helper()
	checkStaleClusterPlan(t, got, fixture)
	if errs := diagnosticErrors(got.diags); len(errs) == 1 && !strings.Contains(errs[0], `node pool "gpu"`) {
		t.Errorf("expected a refusal identifying gpu, got %v", errs)
	}
}

func TestSavedPlanUpgradeRejectsIndependentlyAddedPool(t *testing.T) {
	for _, timing := range []string{"before admission", "at the scale permit"} {
		t.Run(timing, func(t *testing.T) {
			run, fixture := newVersionedSavedClusterRun(t)
			prior, private := createSavedCluster(t, run)
			plan := planSavedGPUUpgrade(t, run, prior, private)
			wantLive := 5
			if timing == "before admission" {
				fixture.setGPU(5)
			} else {
				wantLive = 1
				fixture.defaultGPU = true
				fixture.setGPU(0)
				fixture.gpuAtPermit = wantLive
			}
			checkStaleSavedGPUPlan(t, run.apply(t.Context(), prior, plan), fixture)
			if fixture.upgrades != 0 || fixture.gpu != wantLive || fixture.gpuAtPermit != 0 {
				t.Fatalf("sent %d upgrades, GPU count=%d, pending external resize=%d", fixture.upgrades, fixture.gpu, fixture.gpuAtPermit)
			}
		})
	}
}

func TestReviewProbeExistingPoolChangedAfterUpgrade(t *testing.T) {
	for _, tc := range []struct {
		name       string
		live       int
		duringRead bool
	}{
		{name: "same direction", live: 3},
		{name: "opposite direction", live: 6},
		{name: "at the target", live: 5},
		{name: "at upgrade readback", live: 3, duringRead: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run, fixture, prior, plan := savedWorkersUpgrade(t, 5, map[int][2]int{1: {1, 2}})
			if tc.duringRead {
				fixture.workersAfterUpgrade = tc.live
			} else {
				fixture.workersAtPermit = tc.live
			}
			got := run.apply(t.Context(), prior, plan)
			checkStaleWorkersUpgrade(t, got, fixture, tc.live, 1)
			if fixture.workersAtPermit != 0 {
				t.Error("apply did not read the concurrent resize at the write permit")
			}
		})
	}
}

func TestReview4ProbeExistingPoolOmittedAtUpgradeScalePermit(t *testing.T) {
	run, fixture, prior, plan := savedWorkersUpgrade(t, 5, map[int][2]int{1: {1, 2}})
	fixture.workersAtPermit = 3
	fixture.omitWorkersAtPermit = 2
	checkStaleWorkersUpgrade(t, run.apply(t.Context(), prior, plan), fixture, 3, 1)
	if fixture.omitWorkersAtPermit != 0 {
		t.Error("the write permit did not re-read the missing pool")
	}
}

func TestSavedPlanRejectsExistingPoolOmittedAtUpgradeReadback(t *testing.T) {
	run, fixture, prior, plan := savedWorkersUpgrade(t, 5, map[int][2]int{1: {1, 2}})
	fixture.workersAfterUpgrade = 3
	fixture.omitWorkersAfterUpgrade = true
	checkStaleWorkersUpgrade(t, run.apply(t.Context(), prior, plan), fixture, 3, 1)
}

func TestSavedPlanRejectsExistingPoolOmittedAtSameVersionPermit(t *testing.T) {
	run, fixture := newSavedClusterRun(t)
	prior, private := createSavedCluster(t, run)
	run.config = withValues(t, run.config, map[string]tftypes.Value{nameNodePool: workersValue(5)})
	fixture.workersAtPermit = 3
	fixture.omitWorkersAtPermit = 2
	checkStaleWorkersUpgrade(t, run.apply(t.Context(), prior, run.plan(prior, private)), fixture, 3, 0)
	if fixture.omitWorkersAtPermit != 0 {
		t.Error("the write permit did not re-read the missing pool")
	}
}

func TestSavedPlanCanScaleAfterAnOmittedPoolReappears(t *testing.T) {
	run, fixture, prior, plan := savedWorkersUpgrade(t, 5, map[int][2]int{1: {1, 2}})
	fixture.omitWorkersAtPermit = 1
	checkSuccessfulWorkersUpgrade(t, plan, run.apply(t.Context(), prior, plan), fixture)
	if fixture.omitWorkersAtPermit != 0 {
		t.Error("the write permit did not encounter the omitted pool")
	}
}

func TestSavedPlanUpgradeChecksExistingPoolAtAdmission(t *testing.T) {
	t.Run("planned resize", func(t *testing.T) { checkWorkersUpgradeAdmission(t, 5) })
	t.Run("count kept by the plan", func(t *testing.T) { checkWorkersUpgradeAdmission(t, 2) })
}

func checkWorkersUpgradeAdmission(t *testing.T, want int) {
	t.Helper()
	run, fixture, prior, plan := savedWorkersUpgrade(t, want, nil)
	fixture.setPool(3)
	checkStaleWorkersUpgrade(t, run.apply(t.Context(), prior, plan), fixture, 3, 0)
}

func TestSavedPlanUpgradeChecksExistingPoolBeforeScalingAnotherPool(t *testing.T) {
	run, fixture := newSavedClusterWithEmptyUpgradePool(t)
	prior, private := createSavedCluster(t, run)
	plan := planSavedGPUUpgrade(t, run, prior, private)
	fixture.workersAtPermit = 3
	checkStaleWorkersUpgrade(t, run.apply(t.Context(), prior, plan), fixture, 3, 1)
}

func TestSavedPlanUpgradeChecksExistingPoolBeforePreUpgradeScale(t *testing.T) {
	run, fixture, prior, plan := savedWorkersUpgrade(t, 5, map[int][2]int{2: {5, 8}})
	fixture.workersAtPermit = 3
	checkStaleWorkersUpgrade(t, run.apply(t.Context(), prior, plan), fixture, 3, 0)
}

func TestSavedPlanUpgradeKeepsAnUnchangedPoolCount(t *testing.T) {
	run, fixture, prior, plan := savedWorkersUpgrade(t, 2, nil)
	got := run.apply(t.Context(), prior, plan)
	if errs := diagnosticErrors(got.diags); len(errs) != 0 {
		t.Fatal(errs)
	}
	conforms(t, plan.state, got.state)
	if fixture.upgrades != 1 || fixture.scales != 0 || fixture.patches != 0 || fixture.workers != 2 {
		t.Fatalf("expected one upgrade and two workers, got upgrades=%d scales=%d patches=%d workers=%d", fixture.upgrades, fixture.scales, fixture.patches, fixture.workers)
	}
}

func TestSavedPlanRetryAfterScalingExistingPoolDuringUpgrade(t *testing.T) {
	for _, tc := range []struct {
		name   string
		bounds map[int][2]int
	}{
		{name: "scale after upgrade", bounds: map[int][2]int{1: {1, 2}}},
		{name: "scale before upgrade", bounds: map[int][2]int{2: {5, 8}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run, fixture, prior, plan := savedWorkersUpgrade(t, 5, tc.bounds)
			for range 2 {
				checkSuccessfulWorkersUpgrade(t, plan, run.apply(t.Context(), prior, plan), fixture)
			}
		})
	}
}

func TestSavedPlanRetryRefusesAnotherClusterVersion(t *testing.T) {
	run, fixture, prior, plan := savedWorkersUpgrade(t, 5, nil)
	checkSuccessfulWorkersUpgrade(t, plan, run.apply(t.Context(), prior, plan), fixture)
	fixture.platform.setField("clusterType", verRef(3))

	got := run.apply(t.Context(), prior, plan)
	if errs := diagnosticErrors(got.diags); len(errs) != 1 || !strings.Contains(errs[0], "Cluster binding changed since the plan") {
		t.Fatalf("expected a stale binding refusal, got %v", errs)
	}
	if fixture.upgrades != 1 || fixture.scales != 1 || fixture.patches != 0 {
		t.Fatalf("retry sent writes: %d upgrades, %d scales, %d patches across both applies", fixture.upgrades, fixture.scales, fixture.patches)
	}
}

func TestSavedPlanScaleRefusesClusterVersionChangedAtPermit(t *testing.T) {
	run, fixture := newVersionedSavedClusterRun(t)
	prior, private := createSavedCluster(t, run)
	run.config = withValues(t, run.config, map[string]tftypes.Value{nameNodePool: workersValue(5)})
	plan := run.plan(prior, private)
	fixture.bindingAtPermit = verRef(3)

	got := run.apply(t.Context(), prior, plan)
	if errs := diagnosticErrors(got.diags); len(errs) != 1 || !strings.Contains(errs[0], "Cluster binding changed since the plan") {
		t.Fatalf("expected a stale binding refusal, got %v", errs)
	}
	if fixture.scales != 0 || fixture.upgrades != 0 || fixture.patches != 0 {
		t.Fatalf("sent %d scales, %d upgrades, and %d patches after the binding changed", fixture.scales, fixture.upgrades, fixture.patches)
	}
}

func TestSavedPlanSkipsUpgradeSatisfiedAtPermit(t *testing.T) {
	run, fixture, prior, plan := savedWorkersUpgrade(t, 2, nil)
	fixture.bindingAtPermit = verRef(2)

	got := run.apply(t.Context(), prior, plan)
	if errs := diagnosticErrors(got.diags); len(errs) != 0 {
		t.Fatal(errs)
	}
	conforms(t, plan.state, got.state)
	if bound := recoveryValue(t, got.state, "cluster_type_resolved"); !bound.Equal(str(verRef(2))) {
		t.Errorf("apply recorded binding %s, want %s", bound, verRef(2))
	}
	if fixture.upgrades != 0 || fixture.scales != 0 || fixture.patches != 0 {
		t.Fatalf("sent %d upgrades, %d scales, and %d patches after the binding reached the target", fixture.upgrades, fixture.scales, fixture.patches)
	}
}

func TestSavedPlanRechecksExistingPoolBeforeUpgradeScaleResend(t *testing.T) {
	t.Run("the first request reached target", func(t *testing.T) {
		run, fixture, prior, plan := savedWorkersUpgrade(t, 5, map[int][2]int{1: {1, 2}})
		fixture.workersAtConflict = 5
		checkSuccessfulWorkersUpgrade(t, plan, run.apply(t.Context(), prior, plan), fixture)
	})
	t.Run("another writer changed the count", func(t *testing.T) {
		run, fixture, prior, plan := savedWorkersUpgrade(t, 5, map[int][2]int{1: {1, 2}})
		fixture.workersAtConflict = 3
		got := run.apply(t.Context(), prior, plan)
		errs := diagnosticErrors(got.diags)
		if len(errs) != 1 || !strings.Contains(errs[0], `node pool "workers" changed since the plan`) ||
			!strings.Contains(errs[0], "upgrade already completed") || fixture.scales != 1 || fixture.workers != 3 {
			t.Fatalf("expected stale resend with one scale and workers=3, got %v, scales=%d, workers=%d", errs, fixture.scales, fixture.workers)
		}
	})
}

func savedWorkersUpgrade(t *testing.T, want int, bounds map[int][2]int) (*protocolRun, *savedClusterFixture, tftypes.Value, protoPlan) {
	t.Helper()
	run, fixture := newVersionedSavedClusterRun(t)
	fixture.versions = (&upgradeAPI{bounds: bounds}).handler(t)
	prior, private := createSavedCluster(t, run)
	run.config = withValues(t, run.config, map[string]tftypes.Value{
		nameNodePool: workersValue(want), nameClusterType: str(verRef(2)),
	})
	return run, fixture, prior, run.plan(prior, private)
}

func checkStaleWorkersUpgrade(t *testing.T, got applied, fixture *savedClusterFixture, live, upgrades int) {
	t.Helper()
	checkStaleClusterPlan(t, got, fixture)
	errs := diagnosticErrors(got.diags)
	if len(errs) != 1 || !strings.Contains(errs[0], `node pool "workers"`) || !strings.Contains(errs[0], "Plan again") {
		t.Fatalf("expected a plan-again diagnostic for workers, got %v", errs)
	}
	if fixture.upgrades != upgrades || fixture.workers != live {
		t.Errorf("sent %d upgrades (want %d), workers=%d (want %d)", fixture.upgrades, upgrades, fixture.workers, live)
	}
	if upgrades == 1 {
		if !strings.Contains(errs[0], "upgrade already completed") {
			t.Errorf("expected the refusal to report the completed upgrade, got %v", errs)
		}
		if bound := recoveryValue(t, got.state, "cluster_type_resolved"); !bound.Equal(str(verRef(2))) {
			t.Errorf("apply recorded binding %s, want %s", bound, verRef(2))
		}
	}
}

func checkSuccessfulWorkersUpgrade(t *testing.T, plan protoPlan, got applied, fixture *savedClusterFixture) {
	t.Helper()
	if errs := diagnosticErrors(got.diags); len(errs) != 0 {
		t.Fatal(errs)
	}
	conforms(t, plan.state, got.state)
	if fixture.upgrades != 1 || fixture.scales != 1 || fixture.patches != 0 || fixture.workers != 5 {
		t.Fatalf("expected one upgrade and one scale to five workers, got upgrades=%d scales=%d patches=%d workers=%d", fixture.upgrades, fixture.scales, fixture.patches, fixture.workers)
	}
}

func TestSavedPlanGrowsExistingUnmanagedPool(t *testing.T) {
	run, fixture, prior, plan := planExistingUnmanagedPoolGrowth(t)
	checkUnmanagedPoolEvidence(t, plan.private, `{"gpu":1}`)
	checkSavedPoolApply(t, plan, run.apply(t.Context(), prior, plan), fixture, 1)
	checkSavedPoolApply(t, plan, run.apply(t.Context(), prior, plan), fixture, 1)
}

// A plan that adds a pool state counted before may shrink it from that count.
func TestSavedPlanShrinksExistingUnmanagedPool(t *testing.T) {
	run, fixture := newSavedClusterRun(t)
	fixture.setGPU(4)
	prior, private := createSavedCluster(t, run)
	run.config = withValues(t, run.config, map[string]tftypes.Value{nameNodePool: savedClusterPools(2, 2)})
	plan := run.plan(prior, private)
	checkSavedPoolApply(t, plan, run.apply(t.Context(), prior, plan), fixture, 1)
	if !slices.Equal(fixture.scalesSent(), []string{"gpu=2"}) {
		t.Errorf("sent scales %v, want gpu=2", fixture.scalesSent())
	}
}

func TestSavedPlanRefusesConcurrentResizeOfExistingUnmanagedPool(t *testing.T) {
	for _, when := range []string{"before admission", "at the permit"} {
		t.Run(when, func(t *testing.T) {
			run, fixture, prior, plan := planExistingUnmanagedPoolGrowth(t)
			if when == "before admission" {
				fixture.setGPU(3)
			} else {
				fixture.gpuAtPermit = 3
			}
			checkStaleSavedGPUPlan(t, run.apply(t.Context(), prior, plan), fixture)
			if fixture.gpu != 3 || fixture.gpuAtPermit != 0 || fixture.upgrades != 0 {
				t.Fatalf("expected only the concurrent resize, got gpu=%d, pending count=%d, upgrades=%d",
					fixture.gpu, fixture.gpuAtPermit, fixture.upgrades)
			}
		})
	}
}

func planExistingUnmanagedPoolGrowth(t *testing.T) (*protocolRun, *savedClusterFixture, tftypes.Value, protoPlan) {
	t.Helper()
	run, fixture := newSavedClusterRun(t)
	fixture.setGPU(1)
	prior, private := createSavedCluster(t, run)
	if pools := recoveryValue(t, prior, nameNodePool); !pools.Equal(workersValue(2)) {
		t.Fatalf("unexpected saved pool membership: %s", pools)
	}
	run.config = withValues(t, run.config, map[string]tftypes.Value{nameNodePool: savedClusterPools(2, 2)})
	return run, fixture, prior, run.plan(prior, private)
}

func TestSavedPlanGrowsPlatformDefaultPool(t *testing.T) {
	run, fixture := newSavedClusterRun(t)
	fixture.defaultGPU = true
	fixture.setGPU(0)
	prior, private := createSavedCluster(t, run)
	if pools := recoveryValue(t, prior, nameNodePool); !pools.Equal(workersValue(2)) {
		t.Fatalf("unexpected saved pool base: %s", pools)
	}
	run.config = withValues(t, run.config, map[string]tftypes.Value{nameNodePool: savedClusterPools(2, 2)})
	plan := run.plan(prior, private)
	checkUnmanagedPoolEvidence(t, plan.private, `{}`)
	checkSavedPoolApply(t, plan, run.apply(t.Context(), prior, plan), fixture, 1)
}

func TestSavedPlanRetryAfterAddingPool(t *testing.T) {
	t.Run("same version", func(t *testing.T) {
		run, fixture := newSavedClusterRun(t)
		prior, private := createSavedCluster(t, run)
		run.config = withValues(t, run.config, map[string]tftypes.Value{nameNodePool: savedClusterPools(2, 2)})
		plan := run.plan(prior, private)
		checkSavedPoolApply(t, plan, run.apply(t.Context(), prior, plan), fixture, 1)
		checkSavedPoolApply(t, plan, run.apply(t.Context(), prior, plan), fixture, 1)
	})
	t.Run("upgrade", func(t *testing.T) {
		run, fixture := newSavedClusterWithEmptyUpgradePool(t)
		prior, private := createSavedCluster(t, run)
		plan := planSavedGPUUpgrade(t, run, prior, private)
		checkSavedPoolApply(t, plan, run.apply(t.Context(), prior, plan), fixture, 1)
		checkSavedPoolApply(t, plan, run.apply(t.Context(), prior, plan), fixture, 1)
		if fixture.upgrades != 1 {
			t.Fatalf("expected one upgrade across both applies, got %d", fixture.upgrades)
		}
	})
}

func TestSavedPlanRechecksAddedPoolBeforeScaleResend(t *testing.T) {
	run, fixture := newSavedClusterRun(t)
	prior, private := createSavedCluster(t, run)
	run.config = withValues(t, run.config, map[string]tftypes.Value{nameNodePool: savedClusterPools(2, 2)})
	plan := run.plan(prior, private)
	fixture.deferScale = true
	checkSavedPoolApply(t, plan, run.apply(t.Context(), prior, plan), fixture, 1)
}

func TestSavedPlanRejectsRemovalWithNullPriorCount(t *testing.T) {
	run, fixture := newSavedClusterRun(t)
	fixture.setGPU(2)
	run.config = withValues(t, run.config, map[string]tftypes.Value{nameNodePool: savedClusterPools(2, 2)})
	prior, private := createSavedCluster(t, run)
	pools := withValues(t, savedClusterPools(2, 2), map[string]tftypes.Value{"gpu": clusterPoolTFValueWithoutCount(t)})
	prior = withValues(t, prior, map[string]tftypes.Value{nameNodePool: pools})
	run.config = withValues(t, run.config, map[string]tftypes.Value{
		nameNodePool: workersValue(2), nameDescription: str("drop gpu"),
	})
	plan := run.plan(prior, private)
	fixture.setGPU(5)
	checkStaleSavedGPUPlan(t, run.apply(t.Context(), prior, plan), fixture)
}

func checkSavedPoolApply(t *testing.T, plan protoPlan, got applied, f *savedClusterFixture, scales int) {
	t.Helper()
	if errs := diagnosticErrors(got.diags); len(errs) != 0 {
		t.Errorf("apply: %v", errs)
	} else {
		conforms(t, plan.state, got.state)
	}
	if f.scales != scales || f.patches != 0 || f.gpu != 2 {
		t.Errorf("sent %d scales (want %d) and %d patches, ending with gpu=%d", f.scales, scales, f.patches, f.gpu)
	}
}

func newVersionedSavedClusterRun(t *testing.T) (*protocolRun, *savedClusterFixture) {
	t.Helper()
	run, fixture := newSavedClusterRun(t)
	fixture.versions = (&upgradeAPI{gpuPool: true}).handler(t)
	fixture.gpuAfterUpgrade = true
	fixture.platform.setField("clusterType", verRef(1))
	run.config = withValues(t, run.config, map[string]tftypes.Value{nameClusterType: str(verRef(1))})
	return run, fixture
}

// The cluster already has an empty GPU pool. Version 1 caps it at zero, so
// even though the pool exists, its growth must follow the upgrade.
func newSavedClusterWithEmptyUpgradePool(t *testing.T) (*protocolRun, *savedClusterFixture) {
	t.Helper()
	run, fixture := newVersionedSavedClusterRun(t)
	fixture.gpuAfterUpgrade = false
	fixture.defaultGPU = true
	fixture.setGPU(0)
	fixture.versions = (&upgradeAPI{decorateVersion: func(bound int, body map[string]any) {
		gpu := map[string]any{"id": "gpu", "role": "worker", "nodeCountDefault": 0}
		if bound == 1 {
			gpu["nodeCountMax"] = 0
		}
		appendUpgradeTestPool(t, body, gpu)
	}}).handler(t)
	return run, fixture
}

func planSavedGPUUpgrade(t *testing.T, run *protocolRun, prior tftypes.Value, private []byte) protoPlan {
	t.Helper()
	run.config = withValues(t, run.config, map[string]tftypes.Value{
		nameNodePool: savedClusterPools(2, 2), nameClusterType: str(verRef(2)),
	})
	return run.plan(prior, private)
}

func checkSavedPoolGrowthThenShrink(t *testing.T) {
	t.Helper()
	run, fixture := newSavedClusterRun(t)
	prior, private := createSavedCluster(t, run)
	run.config = withValues(t, run.config, map[string]tftypes.Value{nameNodePool: savedClusterPools(1, 2)})
	got := run.apply(t.Context(), prior, run.plan(prior, private))
	if errs := diagnosticErrors(got.diags); len(errs) != 0 {
		t.Fatal(errs)
	}
	if fixture.scales != 2 || fixture.patches != 0 || fixture.workers != 1 || fixture.gpu != 2 {
		t.Fatalf("apply wrote %d scales and %d patches, ending with workers=%d gpu=%d", fixture.scales, fixture.patches, fixture.workers, fixture.gpu)
	}
}

func savedClusterPools(workers, gpu int) tftypes.Value {
	if gpu == 0 {
		return workersValue(workers)
	}
	return tftypes.NewValue(tftypes.Map{ElementType: clusterPoolTFType()}, map[string]tftypes.Value{
		"workers": clusterPoolTFValue(workers), "gpu": clusterPoolTFValue(gpu),
	})
}

func (tc savedClusterCase) check(t *testing.T) {
	t.Helper()
	run, fixture := newSavedClusterRun(t)
	prior, private := createSavedCluster(t, run)
	if tc.planned != "" {
		run.config = withValues(t, run.config, map[string]tftypes.Value{nameDescription: str(tc.planned)})
	}
	if tc.scale {
		run.config = withValues(t, run.config, map[string]tftypes.Value{nameNodePool: workersValue(4)})
	}
	plan := run.plan(prior, private)
	tc.changeLive(fixture)
	got := run.apply(t.Context(), prior, plan)
	if tc.stale {
		checkStaleClusterPlan(t, got, fixture)
		return
	}
	tc.checkApplied(t, run, plan, got, fixture)
}

func createSavedCluster(t *testing.T, run *protocolRun) (tftypes.Value, []byte) {
	t.Helper()
	null := tftypes.NewValue(run.obj, nil)
	made := run.apply(t.Context(), null, run.plan(null, nil))
	if errs := diagnosticErrors(made.diags); len(errs) != 0 {
		t.Fatal(errs)
	}
	return run.read(made.state, made.private)
}

func newSavedClusterRun(t *testing.T) (*protocolRun, *savedClusterFixture) {
	t.Helper()
	k := pendingKinds()["cluster"]
	values := k.plan(t, k.build(&Meta{}))
	values[nameDescription] = str("base")
	values[nameNodePool] = workersValue(2)
	var id string
	if err := values[k.idAttr].As(&id); err != nil {
		t.Fatal(err)
	}
	platform := &slowPlatform{t: t, id: id, body: k.body, createState: settledState}
	platform.body["description"] = "base"
	fixture := &savedClusterFixture{t: t, platform: platform}
	fixture.setPool(2)
	configured := &protocolHandlerProvider{t: t, handler: fixture,
		aiProvider: &aiProvider{version: "test", lookupEnv: envMap(saEnv(nil))}}
	run := newProtocolRunWithProvider(t, "http://127.0.0.1:1", clusterResourceSuffix, values, nil, configured)
	return run, fixture
}

func (tc savedClusterCase) changeLive(f *savedClusterFixture) {
	if tc.live != "" {
		f.platform.setField("description", tc.live)
	}
	if tc.held || tc.scale && tc.stale {
		f.setPool(3)
	}
	if tc.held {
		f.platform.set(updatingState)
	}
}

func checkStaleClusterPlan(t *testing.T, got applied, f *savedClusterFixture) {
	t.Helper()
	errs := diagnosticErrors(got.diags)
	t.Logf("stale apply diagnostics %v, %d scale writes, %d metadata patches", errs, f.scales, f.patches)
	if len(errs) != 1 || !strings.Contains(errs[0], "changed since the plan") {
		t.Errorf("expected a stale plan error, got %v", errs)
	}
	if f.scales != 0 || f.patches != 0 {
		t.Error("stale plan sent a write")
	}
}

func (tc savedClusterCase) checkApplied(t *testing.T, run *protocolRun, plan protoPlan, got applied, f *savedClusterFixture) {
	t.Helper()
	if errs := diagnosticErrors(got.diags); len(errs) > 0 {
		t.Fatal(errs)
	}
	conforms(t, plan.state, got.state)
	if tc.held {
		f.checkHeld(t)
		f.platform.settle()
	} else if f.scales != 1 || f.patches != 0 {
		t.Errorf("disjoint plan sent %d scale requests and %d metadata patches, want 1 and 0", f.scales, f.patches)
	}
	fresh, _ := run.read(got.state, got.private)
	desc, count := recoveryValue(t, fresh, nameDescription), recoveryValue(t, fresh, nameNodeCount)
	t.Logf("refreshed UID=%s description=%s count=%s", recoveryValue(t, fresh, "uid"), desc, count)
	if !desc.Equal(str(tc.want)) {
		t.Errorf("refresh lost the independent description %q", tc.want)
	}
	if tc.held && !count.Equal(tftypes.NewValue(tftypes.Number, 3)) {
		t.Error("refresh missed the independently scaled count")
	}
}

type savedClusterFixture struct {
	t                       *testing.T
	platform                *slowPlatform
	scales, patches         int
	workers, gpu            int
	workersAtPermit         int
	bindingAtPermit         string
	workersAtConflict       int
	workersAfterUpgrade     int
	omitWorkersAtPermit     int
	omitWorkersAfterUpgrade bool
	gpuAtPermit             int
	defaultGPU              bool
	gpuAfterUpgrade         bool
	versions                http.Handler
	upgrades                int
	deferScale              bool
	suppressFirstUpgrade    bool
	bindingAtUpgradePoll    string
	bindingAfterUpgradePoll string
	firstUpgradeExecution   *string
	executionAtUpgradePoll  string
	refuseSecondUpgrade     bool
	scaleExecution          string
	sent                    []string // Every write that was taken, in order.
	workerLabels            any
	afterPatch, afterScale  func() // Each runs once, after the next such write was taken.
}

func (f *savedClusterFixture) setPool(n int) {
	f.workers = n
	f.setGPU(f.gpu)
}

func (f *savedClusterFixture) setGPU(n int) {
	f.gpu = n
	workers := map[string]any{"id": "workers", "nodeCount": f.workers}
	if f.workerLabels != nil {
		workers["labels"] = f.workerLabels
	}
	pools := []any{workers}
	if n != 0 || f.defaultGPU {
		pools = append(pools, map[string]any{"id": "gpu", "nodeCount": n})
	}
	f.platform.setField("nodePools", pools)
	f.platform.setField("nodeCount", f.workers+n)
}

func (f *savedClusterFixture) checkHeld(t *testing.T) {
	t.Helper()
	f.platform.mu.Lock()
	state := f.platform.state
	f.platform.mu.Unlock()
	t.Logf("metadata returned while the platform was %s", state)
	if f.scales != 0 || f.patches != 1 || state != updatingState {
		t.Fatalf("held scale: writes = %d scale and %d metadata, state = %s", f.scales, f.patches, state)
	}
}

func (f *savedClusterFixture) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	switch {
	case f.versions != nil && strings.Contains(req.URL.Path, "/cluster-types/"):
		f.versions.ServeHTTP(w, req)
		return
	case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/clusters/"+f.platform.id):
		f.readCluster(w, req)
		return
	case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/scale"):
		if !f.scale(w, req) {
			return
		}
		if after := f.afterScale; after != nil {
			f.afterScale = nil
			defer after()
		}
		req = req.Clone(req.Context())
		req.Method = http.MethodGet
		req.URL.Path = strings.TrimSuffix(req.URL.Path, "/scale")
	case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/upgrade"):
		if !f.upgrade(w, req) {
			return
		}
		req = req.Clone(req.Context())
		req.Method = http.MethodGet
		req.URL.Path = strings.TrimSuffix(req.URL.Path, "/upgrade")
	case req.Method == http.MethodPatch && strings.HasSuffix(req.URL.Path, "/clusters/"+f.platform.id):
		f.patch(req)
		if after := f.afterPatch; after != nil {
			f.afterPatch = nil
			defer after()
		}
	}
	f.platform.handler().ServeHTTP(w, req)
}

func (f *savedClusterFixture) readCluster(w http.ResponseWriter, req *http.Request) {
	f.resizeAtPermit(req)
	if f.upgrades == 1 {
		if f.bindingAtUpgradePoll != "" {
			f.platform.setField("clusterType", f.bindingAtUpgradePoll)
			f.bindingAtUpgradePoll = ""
		}
		if f.bindingAfterUpgradePoll != "" {
			defer f.platform.setField("clusterType", f.bindingAfterUpgradePoll)
			f.bindingAfterUpgradePoll = ""
		}
		if f.executionAtUpgradePoll != "" {
			f.setUpgradeExecution(f.executionAtUpgradePoll)
			f.executionAtUpgradePoll = ""
		}
	}
	if f.omitWorkers(req) {
		f.platform.setField("nodePools", []any{})
		defer f.setGPU(f.gpu)
	}
	f.platform.handler().ServeHTTP(w, req)
}

func (f *savedClusterFixture) omitWorkers(req *http.Request) bool {
	if f.scales != 0 {
		return false
	}
	if f.omitWorkersAtPermit > 0 && req.Context().Value(scaleRequestKey{}) != nil {
		f.omitWorkersAtPermit--
		return true
	}
	return f.omitWorkersAfterUpgrade && f.upgrades > 0
}

func (f *savedClusterFixture) resizeAtPermit(req *http.Request) {
	scaling := req.Context().Value(scaleRequestKey{}) != nil
	if f.bindingAtPermit != "" && (scaling || req.Context().Value(clusterUpgradeRequestKey{}) == true) {
		f.platform.setField("clusterType", f.bindingAtPermit)
		f.bindingAtPermit = ""
	}
	if f.workersAtPermit != 0 && scaling {
		f.setPool(f.workersAtPermit)
		f.workersAtPermit = 0
	}
	if f.gpuAtPermit != 0 && (scaling || req.Context().Value(clusterMetadataPatchKey{}) != nil) {
		f.setGPU(f.gpuAtPermit)
		f.gpuAtPermit = 0
	}
}

func (f *savedClusterFixture) upgrade(w http.ResponseWriter, req *http.Request) bool {
	f.upgrades++
	if f.refuseSecondUpgrade && f.upgrades == 2 {
		refuseWith(w, http.StatusBadRequest)
		return false
	}
	var body k0rdent.UpgradeClusterRequest
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil || body.ClusterTypeVersionId == nil {
		f.t.Errorf("upgrade request: %v, %+v", err, body)
		w.WriteHeader(http.StatusBadRequest)
		return false
	}
	if !f.suppressFirstUpgrade || f.upgrades != 1 {
		f.platform.setField("clusterType", upgradeTypeRef+"/versions/"+body.ClusterTypeVersionId.String())
		if f.gpuAfterUpgrade {
			f.defaultGPU = true
			f.setGPU(f.gpu)
		}
	}
	execution := fmt.Sprintf("upgrade-%d", f.upgrades)
	if f.upgrades == 1 && f.firstUpgradeExecution != nil {
		execution = *f.firstUpgradeExecution
	}
	f.setUpgradeExecution(execution)
	if f.workersAfterUpgrade != 0 {
		f.setPool(f.workersAfterUpgrade)
	}
	return true
}

func (f *savedClusterFixture) setUpgradeExecution(execution string) {
	if execution == "" {
		f.platform.setField("operation", nil)
		return
	}
	f.platform.setField("operation", map[string]any{"executionId": execution, "status": "succeeded"})
}

func (f *savedClusterFixture) scale(w http.ResponseWriter, req *http.Request) bool {
	f.scales++
	if f.workersAtConflict != 0 {
		f.setPool(f.workersAtConflict)
		f.workersAtConflict = 0
		refuseWith(w, http.StatusConflict)
		return false
	}
	if f.deferScale {
		f.deferScale = false
		f.setGPU(2)
		refuseWith(w, http.StatusConflict)
		return false
	}
	var body struct {
		Pools []struct {
			ID        string
			NodeCount int
		} `json:"nodePools"`
	}
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil || len(body.Pools) == 0 {
		f.t.Errorf("scale request: %v, %+v", err, body)
		w.WriteHeader(http.StatusBadRequest)
		return false
	}
	for _, pool := range body.Pools {
		if pool.ID == "gpu" {
			f.setGPU(pool.NodeCount)
		} else {
			f.setPool(pool.NodeCount)
		}
		f.sent = append(f.sent, fmt.Sprintf("%s=%d", pool.ID, pool.NodeCount))
		f.t.Logf("scale wrote %s=%d", pool.ID, pool.NodeCount)
	}
	if f.scaleExecution != "" {
		f.setUpgradeExecution(f.scaleExecution)
	}
	return true
}

func (f *savedClusterFixture) patch(req *http.Request) {
	f.patches++
	raw, err := io.ReadAll(req.Body)
	req.Body = io.NopCloser(bytes.NewReader(raw))
	var body map[string]any
	if err = errors.Join(err, json.Unmarshal(raw, &body)); err != nil {
		f.t.Errorf("cluster patch: %v", err)
	}
	f.sent = append(f.sent, strings.Join(slices.Sorted(maps.Keys(body)), "+"))
	for field, value := range body {
		switch field {
		case "tags": // The platform handler records them.
		case "nodePools":
			f.patchPools(value)
		default:
			f.platform.setField(field, value)
		}
		if field == "securityGroups" || field == "nodePools" {
			f.setUpgradeExecution("own-" + field)
		}
	}
}

// patchPools applies the supplied labels to workers.
func (f *savedClusterFixture) patchPools(sent any) {
	pools, ok := sent.([]any)
	if !ok || len(pools) != 1 {
		f.t.Errorf("want a node pool patch with a list of one pool, got %v", sent)
		return
	}
	pool, ok := pools[0].(map[string]any)
	if !ok {
		f.t.Errorf("want a node pool patch with an object for the pool, got %v", pools[0])
		return
	}
	f.workerLabels = pool["labels"]
	f.setGPU(f.gpu)
}
