package provider

import (
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func savedTwoStepUpgrade(t *testing.T, workers int) (*protocolRun, *savedClusterFixture, tftypes.Value, protoPlan) {
	t.Helper()
	run, fixture := newVersionedSavedClusterRun(t)
	fixture.versions = (&upgradeAPI{bounds: map[int][2]int{1: {1, 2}, 2: {1, 2}}}).handler(t)
	prior, private := createSavedCluster(t, run)
	run.config = withValues(t, run.config, map[string]tftypes.Value{
		nameClusterType: str(verRef(4)),
		nameNodePool:    workersValue(workers),
	})
	return run, fixture, prior, run.plan(prior, private)
}

func TestReviewConcurrentIntermediateIsNotThisPlansFinalWrite(t *testing.T) {
	run, fixture, prior, plan := savedTwoStepUpgrade(t, 5)
	// The accepted v1 -> v2 request settles at v1. The next cluster read
	// would see the v2 binding written by someone else after the poll.
	fixture.suppressFirstUpgrade = true
	fixture.bindingAfterUpgradePoll = verRef(2)

	got := run.apply(t.Context(), prior, plan)
	checkUpgradeStepDidNotTake(t, got, fixture)
}

func TestSavedPlanUpgradeStepSettlesAtPrior(t *testing.T) {
	run, fixture, prior, plan := savedTwoStepUpgrade(t, 5)
	fixture.suppressFirstUpgrade = true

	got := run.apply(t.Context(), prior, plan)
	checkUpgradeStepDidNotTake(t, got, fixture)
	if bound := recoveryValue(t, got.state, "cluster_type_resolved"); !bound.Equal(str(verRef(1))) {
		t.Fatalf("apply recorded binding %s, want %s", bound, verRef(1))
	}
}

func TestSavedPlanUpgradeContinuesFromObservedIntermediate(t *testing.T) {
	run, fixture, prior, plan := savedTwoStepUpgrade(t, 5)
	got := run.apply(t.Context(), prior, plan)
	checkTwoStepUpgradeReachedTarget(t, plan, got, fixture)
}

func TestSavedPlanUpgradeStepUsesAcceptedExecution(t *testing.T) {
	t.Run("same execution", func(t *testing.T) {
		run, fixture, prior, plan := savedTwoStepUpgrade(t, 5)
		fixture.firstUpgradeExecution = new("our-upgrade")
		got := run.apply(t.Context(), prior, plan)
		checkTwoStepUpgradeReachedTarget(t, plan, got, fixture)
	})
	t.Run("another execution", func(t *testing.T) {
		run, fixture, prior, plan := savedTwoStepUpgrade(t, 5)
		fixture.firstUpgradeExecution = new("our-upgrade")
		fixture.executionAtUpgradePoll = "another-upgrade"
		got := run.apply(t.Context(), prior, plan)
		checkUpgradeOperationUnidentified(t, got, fixture)
	})
}

func TestSavedPlanUpgradeRefusesUnidentifiedIntermediate(t *testing.T) {
	for _, tc := range []struct {
		name     string
		accepted string
		poll     string
	}{
		{name: "binding only response"},
		{name: "other writer execution without accepted ID", poll: "other-upgrade"},
		{name: "other writer execution with accepted ID", accepted: "our-upgrade", poll: "other-upgrade"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run, fixture, prior, plan := savedTwoStepUpgrade(t, 5)
			fixture.suppressFirstUpgrade = true
			fixture.bindingAtUpgradePoll = verRef(2)
			fixture.firstUpgradeExecution = &tc.accepted
			fixture.executionAtUpgradePoll = tc.poll

			checkUpgradeOperationUnidentified(t, run.apply(t.Context(), prior, plan), fixture)
		})
	}
}

func TestSavedPlanUpgradeMatchesExecutionAtEveryStep(t *testing.T) {
	run, fixture, prior, plan := savedTwoStepUpgrade(t, 5)
	fixture.firstUpgradeExecution = new("first-step")
	checkTwoStepUpgradeReachedTarget(t, plan, run.apply(t.Context(), prior, plan), fixture)
}

func TestUpgradeIdentifiesOperationFromLastInFlightRead(t *testing.T) {
	for _, tc := range []struct {
		name    string
		rewrite func(map[string]any)
		want    string
	}{
		{name: "matching execution before settlement", want: "upgrade 2,upgrade 4,scale 5"},
		{name: "different execution before settlement", rewrite: func(body map[string]any) {
			body["operation"] = map[string]any{"executionId": "other-upgrade", "status": "running"}
		}, want: "upgrade 2"},
		{name: "missing execution before settlement", rewrite: func(body map[string]any) {
			delete(body, "operation")
		}, want: "upgrade 2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := &upgradeAPI{bound: 1, state: "active", workers: 2, bounds: map[int][2]int{1: {1, 2}, 2: {1, 2}}}
			api.decorateRead = func(_ int, body map[string]any) {
				switch {
				case body["state"] == "active":
					delete(body, "operation")
				case tc.rewrite != nil:
					tc.rewrite(body)
				}
			}
			got := runUpgrade(t, api, 4, 5)
			if calls := strings.Join(api.calls, ","); calls != tc.want {
				t.Errorf("writes = %s, want %s", calls, tc.want)
			}
			if got.Diagnostics.HasError() != (tc.rewrite != nil) {
				t.Errorf("diagnostics = %v", got.Diagnostics)
			}
		})
	}
}

func checkUpgradeOperationUnidentified(t *testing.T, got applied, fixture *savedClusterFixture) {
	t.Helper()
	errs := diagnosticErrors(got.diags)
	t.Logf("diagnostics=%v, upgrades=%d scales=%d patches=%d", errs, fixture.upgrades, fixture.scales, fixture.patches)
	checkUpgradeBindingWrites(t, fixture, 1, 0)
	if len(errs) != 1 || !strings.Contains(errs[0], "The platform did not identify the upgrade to version 2 as this apply's own operation") ||
		!strings.Contains(errs[0], "Nothing further was sent") ||
		!strings.Contains(errs[0], "Planning again continues from the cluster's current version") {
		t.Fatalf("expected the unidentified upgrade operation diagnostic, got %v", errs)
	}
}

func TestSavedPlanRetryRefusesIntermediateFromEarlierApply(t *testing.T) {
	run, fixture, prior, plan := savedTwoStepUpgrade(t, 2)
	fixture.refuseSecondUpgrade = true
	got := run.apply(t.Context(), prior, plan)
	if !got.state.IsKnown() || !recoveryValue(t, got.state, "cluster_type_resolved").Equal(str(verRef(2))) {
		t.Fatalf("interrupted apply did not record version 2: %v", got.state)
	}
	if errs := diagnosticErrors(got.diags); len(errs) != 1 || fixture.upgrades != 2 {
		t.Fatalf("expected one refused second step, got %v, upgrades=%d", errs, fixture.upgrades)
	}

	retry := run.apply(t.Context(), prior, plan)
	errs := diagnosticErrors(retry.diags)
	if len(errs) != 1 || !strings.Contains(errs[0], "Cluster binding changed since the plan") {
		t.Fatalf("expected stale binding refusal, got %v", errs)
	}
	checkUpgradeBindingWrites(t, fixture, 2, 0)

	fresh, private := run.read(got.state, got.private)
	freshPlan := run.plan(fresh, private)
	finished := run.apply(t.Context(), fresh, freshPlan)
	if errs := diagnosticErrors(finished.diags); len(errs) != 0 {
		t.Fatal(errs)
	}
	conforms(t, freshPlan.state, finished.state)
	checkUpgradeBindingWrites(t, fixture, 3, 0)
}

func checkUpgradeStepDidNotTake(t *testing.T, got applied, fixture *savedClusterFixture) {
	t.Helper()
	errs := diagnosticErrors(got.diags)
	t.Logf("diagnostics=%v, upgrades=%d scales=%d patches=%d", errs, fixture.upgrades, fixture.scales, fixture.patches)
	if len(errs) != 1 || !strings.Contains(errs[0], "upgrade step to version 2 did not take effect") ||
		!strings.Contains(errs[0], "Nothing further was sent") {
		t.Fatalf("expected the upgrade step diagnostic, got %v", errs)
	}
	checkUpgradeBindingWrites(t, fixture, 1, 0)
}

func checkTwoStepUpgradeReachedTarget(t *testing.T, plan protoPlan, got applied, fixture *savedClusterFixture) {
	t.Helper()
	if errs := diagnosticErrors(got.diags); len(errs) != 0 {
		t.Fatal(errs)
	}
	conforms(t, plan.state, got.state)
	if bound := recoveryValue(t, got.state, "cluster_type_resolved"); !bound.Equal(str(verRef(4))) {
		t.Fatalf("apply recorded binding %s, want %s", bound, verRef(4))
	}
	checkUpgradeBindingWrites(t, fixture, 2, 1)
}

func checkUpgradeBindingWrites(t *testing.T, fixture *savedClusterFixture, upgrades, scales int) {
	t.Helper()
	if fixture.upgrades != upgrades || fixture.scales != scales || fixture.patches != 0 {
		t.Fatalf("writes: upgrades=%d scales=%d patches=%d, want %d upgrades, %d scales, no patches",
			fixture.upgrades, fixture.scales, fixture.patches, upgrades, scales)
	}
}
