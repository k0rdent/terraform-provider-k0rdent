package main

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

func TestStorageLeftoverAllowsEarlyDeletesOnlyAfterClusterRemoval(t *testing.T) {
	const volume = `persistent volume "pvc-fixture" still exists after the claim was deleted. Check backing volume "csi-fixture" in the storage system: context deadline exceeded`
	for _, tc := range []struct {
		name, extraLog string
		status         int
		goesOn         bool
	}{
		{name: "confirmed gone", status: http.StatusNotFound, goesOn: true},
		{name: "cluster remains", status: http.StatusOK},
		{name: "cannot read cluster", status: http.StatusForbidden},
		{name: "ambiguous cleanup", status: http.StatusNotFound, extraLog: "\nthe cleanup destroy FAILED. The cluster may still exist"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := unreadyCreateDriver(t, "   ✗ "+volume+tc.extraLog, tc.status)
			failure := d.runMake(t.Context(), fixtureStep(stepStorage), []string{"live-storage"}, nil)
			if errors.Is(failure, errStorageVolumeLeftover) != tc.goesOn || errors.Is(failure, errHardwareLeftover) == tc.goesOn {
				t.Fatalf("unexpected cleanup classification: %v", failure)
			}
			synctest.Test(t, func(t *testing.T) {
				l := &landscape{budget: 3, fails: map[string]error{stepStorage: failure}}
				if err := l.run(t, ""); err == nil || !strings.Contains(err.Error(), `"pvc-fixture"`) || !strings.Contains(err.Error(), `"csi-fixture"`) {
					t.Fatalf("got %v, want the run to fail and name both volumes", err)
				}
				if l.status(stepStorage) != proofFailed {
					t.Errorf("storage status = %s, want failed", l.status(stepStorage))
				}
				if tc.goesOn {
					l.find(t, testmatrix.PipelineEarlyDeleteTest)
					if l.status(stepSweep) != proofFailed {
						t.Errorf("sweep status = %s, want failed while the known volume is unverified", l.status(stepSweep))
					}
				} else if l.status(stepEarlyDeletes) != proofSkipped {
					t.Errorf("early deletes status = %s, want skipped when storage cleanup is unsafe", l.status(stepEarlyDeletes))
				}
				l.find(t, stepSweep)
				if err := verifyHardwareReceipt(releaseReceipt{CapacitySource: fixtureCapacitySource, Steps: l.rows}, fixtureHardwareSteps(), "", "", true); err == nil {
					t.Error("the run with a storage leftover counts as release proof")
				}
			})
		})
	}
}
