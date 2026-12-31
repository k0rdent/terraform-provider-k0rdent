package main

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

func TestWalkthroughFileStoreRetryLetsEarlyDeletesRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		steps := fixtureHardwareSteps()
		rows := passedRows(steps)
		rest := &rows[slices.Index(steps, fixtureStep(stepRest))]
		rest.Status, rest.Reason = proofNotProven, unreadyCreateReason
		l := &landscape{budget: 3, rows: rows, fails: map[string]error{stepRest: errWalkthroughFileStore}}
		if err := l.run(t, stepEarlyDeletes); !errors.Is(err, errWalkthroughFileStore) {
			t.Fatalf("resume error = %v", err)
		}
		if l.status(stepRest) != proofFailed || l.status(stepSweep) != proofFailed || l.status(stepEarlyDeletes) != proofPassed {
			t.Errorf("rest = %s, sweep = %s, early deletes = %s", l.status(stepRest), l.status(stepSweep), l.status(stepEarlyDeletes))
		}
	})
}

func TestWalkthroughFileStoreFailureLetsFollowingCasesRunAfterRelease(t *testing.T) {
	const store = `file store "walkthrough-store" in region "east", project "demo"`
	for _, step := range []string{stepRest, stepUpgradeWalkthroughs} {
		for _, tc := range []struct {
			name, extra string
			stillHeld   bool
			unsafe      bool
		}{
			{name: "released"},
			{name: "capacity still held", stillHeld: true},
			{name: "file store quota", extra: "The file store create returned QUOTA_EXCEEDED."},
			{name: "unconfirmed cleanup", extra: realapi.WalkthroughCleanupUnconfirmed, unsafe: true},
		} {
			t.Run(step+"/"+tc.name, func(t *testing.T) {
				log := realapi.WalkthroughFileStoreFailure + store + "\n" + tc.extra
				d := unreadyCreateDriver(t, log, http.StatusNotFound)
				args := []string{targetRestReal}
				if step == stepUpgradeWalkthroughs {
					args[0] = targetUpgradeReal
				}
				failure := d.runMake(t.Context(), fixtureStep(step), args, nil)
				confirmed := !tc.unsafe
				if errors.Is(failure, errWalkthroughFileStore) != confirmed || errors.Is(failure, errHardwareLeftover) == confirmed {
					t.Fatalf("failure classification: %v", failure)
				}
				synctest.Test(t, func(t *testing.T) {
					l := &landscape{budget: 3, nodes: map[string]int64{step: 3}, fails: map[string]error{step: failure}}
					l.free = func() int64 {
						l.mu.Lock()
						defer l.mu.Unlock()
						for _, r := range l.runs {
							if tc.stillHeld && r.step.Step == step {
								return 2
							}
						}
						return 3
					}
					err := l.run(t, "")
					if err == nil || l.status(step) != proofFailed {
						t.Fatalf("step status %s, run error %v", l.status(step), err)
					}
					if !confirmed {
						if l.status(stepPipelineScale) != proofSkipped || l.status(stepEarlyDeletes) != proofSkipped {
							t.Fatalf("pipeline cases ran with unsafe cleanup: %v", l.startOrder())
						}
						return
					}
					l.find(t, testmatrix.PipelineScaleFromZeroTest)
					l.find(t, testmatrix.PipelineEarlyDeleteTest)
					if l.status(stepSweep) != proofFailed || !strings.Contains(err.Error(), store) {
						t.Fatalf("sweep = %s, run error %v", l.status(stepSweep), err)
					}
					if err := verifyHardwareReceipt(releaseReceipt{CapacitySource: fixtureCapacitySource, Steps: l.rows}, fixtureHardwareSteps(), "", "", true); err == nil {
						t.Fatal("a release can use the failed walkthrough's proof")
					}
					if tc.stillHeld {
						return
					}
					// The resume follows a fresh sweep after manual removal.
					delete(l.fails, step)
					if err := l.run(t, step); err != nil || l.status(step) != proofPassed || l.status(stepSweep) != proofPassed {
						t.Fatalf("after manual removal, step = %s, sweep = %s, error %v", l.status(step), l.status(stepSweep), err)
					}
				})
			})
		}
	}
}
