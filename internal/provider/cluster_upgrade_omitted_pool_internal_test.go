package provider

import (
	"strings"
	"testing"
)

func TestUpgradeRefusedGrowthKeepsCountsOfOmittedPools(t *testing.T) {
	fixture := upgradeScaleReadback{api: upgradeAPI{bound: 1, state: "active", workers: 2, trackScales: true},
		cpuMin: 1, omitOnFailure: true}
	state, diags := fixture.run(t)
	if !diags.HasError() || fixture.scales != 1 {
		t.Fatalf("writes = %d, diagnostics = %v, want growth to stop before shrink", fixture.scales, diags)
	}
	detail := diagText(diags)
	if !strings.Contains(detail, "no count for `workers`") || strings.Contains(detail, "0 node(s) in") {
		t.Errorf("diagnostics assert a count for an omitted pool: %s", detail)
	}
	requireUpgradePoolCount(t, state, "workers", 2)
	requireUpgradePoolCount(t, state, "cpu", 2)
}
