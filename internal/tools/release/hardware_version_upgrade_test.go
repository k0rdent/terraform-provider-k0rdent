package main

import (
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
)

const (
	upgradeV1          = "11111111-1111-4111-8111-111111111111"
	upgradeV2          = "22222222-2222-4222-8222-222222222222"
	upgradeV3          = "33333333-3333-4333-8333-333333333333"
	baselineCatalog    = "PASS real/" + realapi.HardwareCatalogProof + " gpu lists 2 available versions and pins " + upgradeV2 + "\n"
	upgradeCatalogLine = "PASS real/" + realapi.HardwareVersionUpgradeCatalog + " gpu available versions "
)

func TestHardwareReceiptRequiresAClusterTypeUpgradeResult(t *testing.T) {
	const prefix = " real/" + realapi.HardwareVersionUpgradeStep + " "
	const twoVersions = upgradeCatalogLine + upgradeV1 + " " + upgradeV2 + "\n"
	skipped := upgradeCatalogLine + upgradeV1 + "\nSKIP" + prefix + realapi.HardwareVersionUpgradeOmitted
	passed := twoVersions + "PASS" + prefix + upgradeV1 + " to " + upgradeV2 + ", one accepted provider upgrade request, same cluster UID and 3 nodes, Ready Node, empty plan in 2s"
	for _, tc := range []struct{ name, line, want string }{
		{"shown", passed, proofPassed},
		{"one version", skipped, clusterTypeUpgradeNotShown},
		{"incompatible", twoVersions + "SKIP" + prefix + realapi.HardwareVersionUpgradeIncompatible, clusterTypeUpgradeIncompatible},
		{"missing catalog", strings.TrimPrefix(passed, twoVersions), ""},
		{"nonadjacent", strings.Replace(passed, twoVersions, upgradeCatalogLine+upgradeV1+" "+upgradeV3+" "+upgradeV2+"\n", 1), ""},
		{"missing", "", ""},
		{"unclear", "PASS" + prefix + "upgrade applied", ""},
		{"no request evidence", strings.Replace(passed, "one accepted provider upgrade request, ", "", 1), ""},
		{"refused", "FAIL" + prefix + "target refused", ""},
		{"failed", "FAIL" + prefix + "upgrade left the cluster failed", ""},
		{"stopped", "STOP" + prefix + "interrupted", ""},
		{"ambiguous", passed + "\n" + skipped, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := loggedClusterTypeUpgrade(strings.NewReader(baselineCatalog + tc.line))
			if result != tc.want || (err != nil) != (tc.want == "") {
				t.Fatalf("result %q, error %v, want result %q", result, err, tc.want)
			}
			row := releaseProofRow{releaseStep: releaseStep{Step: stepRest}, ClusterTypeUpgrade: result}
			if err := row.verifyClusterTypeUpgrade(); (err != nil) != (tc.want == "") {
				t.Errorf("the receipt accepted %q with error %v", result, err)
			}
			notes := (releaseReceipt{Steps: []releaseProofRow{row}}).releaseNotes()
			if strings.Contains(notes, "was not shown on hardware") != strings.HasPrefix(tc.want, "not shown: ") {
				t.Errorf("unexpected release notes %q", notes)
			}
		})
	}
}

func TestHardwareReceiptRejectsContradictoryClusterTypeUpgradeSkip(t *testing.T) {
	log := baselineCatalog + upgradeCatalogLine + upgradeV1 + " " + upgradeV2 + "\n" +
		"SKIP real/" + realapi.HardwareVersionUpgradeStep + " " + realapi.HardwareVersionUpgradeOmitted + "\n"
	if verdict, err := loggedClusterTypeUpgrade(strings.NewReader(log)); err == nil {
		t.Fatalf("the receipt accepted %q despite the catalog proof: %s", verdict, log)
	}
}

func TestHardwareReceiptUsesTheWorkerCatalog(t *testing.T) {
	const worker = upgradeCatalogLine + upgradeV1 + "\n"
	const omitted = "SKIP real/" + realapi.HardwareVersionUpgradeStep + " " + realapi.HardwareVersionUpgradeOmitted + "\n"
	if verdict, err := loggedClusterTypeUpgrade(strings.NewReader(baselineCatalog + worker + omitted)); err != nil || verdict != clusterTypeUpgradeNotShown {
		t.Fatalf("the worker catalog has one available version, got %q, %v", verdict, err)
	}
}

func TestHardwareReceiptRejectsMismatchedClusterTypes(t *testing.T) {
	const skipped = upgradeCatalogLine + upgradeV1 + "\nSKIP real/" + realapi.HardwareVersionUpgradeStep + " " + realapi.HardwareVersionUpgradeOmitted + "\n"
	otherType := strings.Replace(baselineCatalog, " gpu ", " gpu-large ", 1)
	if verdict, err := loggedClusterTypeUpgrade(strings.NewReader(otherType + skipped)); err == nil {
		t.Errorf("the release check accepted a skip for a different cluster type: %q", verdict)
	}

	d := hardwarePlatformDriver(t, 3, 0)
	step := fixtureStep(stepRest)
	sweep := fixtureStep(stepSweep)
	log := strings.Replace(restPassLog, "catalog-content gpu ", "catalog-content gpu-large ", 1)
	evidenceMake(t, d, "#!/bin/sh\ncat <<'END'\n"+log+"END\n")
	row, err := runHardwareStep(t.Context(), d, step)
	if err == nil || !strings.Contains(err.Error(), `cluster type "gpu-large" in the walkthrough catalog and "gpu" in the upgrade catalog`) {
		t.Errorf("the release check returned %v for different cluster types", err)
	}
	receipt := releaseReceipt{CapacitySource: fixtureCapacitySource, Steps: []releaseProofRow{row, {releaseStep: sweep, Status: proofPassed}}}
	if err := verifyHardwareReceipt(receipt, []releaseStep{step, sweep}, "", "", true); err == nil {
		t.Error("the receipt accepted different cluster types")
	}
}
