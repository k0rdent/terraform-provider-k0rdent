package main

import (
	"errors"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func TestARunRefusesAPinnedClusterVersion(t *testing.T) {
	d, _ := evidenceDriver(t)
	d.do[pinnedClusterVersion] = "7c20c6ad-1b5f-400f-b572-7ff2a0e14bb1"
	if _, err := newHardwareReleaseDriver(d.do, nil); err == nil || !strings.Contains(err.Error(), pinnedClusterVersion) {
		t.Errorf("a pinned version returned %v, want a refusal that names the setting", err)
	}
}

// A new version of the cluster type can come out hours after the run was sized.
func TestAStepIsSizedAgainBeforeItCreates(t *testing.T) {
	t.Setenv("REAL_API_KUBE_CONTEXT", "")
	step := fixtureStep(stepStorage)
	for _, grew := range []bool{false, true} {
		d := hardwarePlatformDriverWithCatalogs(t, hardwareQuotaHTTP(t, "3"), 0, `{"shareTypes":[{"state":"active"}],"totalCount":1}`)
		if grew { // sized from a version whose pools were smaller
			small := int32(0)
			d.catalog = map[string][]k0rdent.ClusterTypeNodePool{platformClusterType: {
				{Id: "control-plane", Role: k0rdent.NodePoolRoleControlPlane, NodeCountDefault: &small},
				{Id: "workers", Role: k0rdent.NodePoolRoleWorker, NodeCountMin: &small}}}
		}
		cases, err := d.cases(t.Context(), step)
		if err != nil {
			t.Fatal(err)
		}
		_, err = cases[0].run(t.Context())
		row := failedHardwareRow(step, err)
		if grew != errors.Is(err, errHardwareCapacityInsufficient) || grew != row.WaitingForHardware || grew && row.Status == proofPassed {
			t.Errorf("a cluster type that grew = %t returned %v, recorded as %s, waiting %t", grew, err, row.Status, row.WaitingForHardware)
		}
	}
}

func TestOnlyALackOfServersWaitsForHardware(t *testing.T) {
	const short = "FAIL  real/full-everything-pool-grow-servers  no room for 1 more servers after 1h0m0s: the landscape has 0 free servers"
	const after = "FAIL  real/full-everything-pool-grow-apply  not checked, because it needs full-everything-pool-grow-servers, which didn't pass"
	for name, tc := range map[string]struct {
		log   string
		waits bool
	}{
		"no server":                 {short + "\n" + after, true},
		"no server, and a real bug": {short + "\nFAIL  real/full-everything-pool-update-replan  exit 2", false},
		"a failed cleanup":          {short + "\nFAIL  cleanup full-everything  exit 1", false},
		"a real bug":                {"FAIL  real/full-everything-pool-update-replan  exit 2", false},
		"nothing said":              {"", false},
	} {
		t.Run(name, func(t *testing.T) {
			d := hardwarePlatformDriver(t, 3, 0)
			evidenceMake(t, d, "#!/bin/sh\ncat <<'END'\n"+tc.log+"\nEND\nexit 1\n")
			row, err := runHardwareStep(t.Context(), d, fixtureStep(stepRest))
			if err == nil || row.Status != proofFailed || row.WaitingForHardware != tc.waits {
				t.Errorf("recorded as %s, waiting %t, with %v, want waiting %t and never a pass", row.Status, row.WaitingForHardware, err, tc.waits)
			}
		})
	}
}
