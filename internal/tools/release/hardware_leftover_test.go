package main

import (
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

func TestAFailedCleanupIsFoundInTheLog(t *testing.T) {
	t.Parallel()
	for _, marker := range leftoverMarkers {
		if err := leftoverIn(strings.NewReader("=== RUN x\n    x_test.go:12: " + marker + " fixture\n--- FAIL: x (1.0s)\n")); !errors.Is(err, errHardwareLeftover) {
			t.Errorf("%q isn't seen as a leftover: %v", marker, err)
		}
	}
	if err := leftoverIn(strings.NewReader("--- FAIL: x (1.0s)\n    x_test.go:12: the plan isn't empty\n")); err != nil {
		t.Errorf("an ordinary failure counts as a leftover: %v", err)
	}
}

// An ordinary failure leaves the others alone. One that may have left servers
// behind lets nothing new start.
func TestOnlyALeftoverStopsNewStartsPastTheGate(t *testing.T) {
	t.Parallel()
	for _, left := range []bool{false, true} {
		t.Run(fmt.Sprintf("leftover %t", left), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			synctest.Test(t, func(t *testing.T) {
				broken := errors.New("the plan isn't empty")
				if left {
					broken = errors.Join(broken, errHardwareLeftover)
				}
				l := &phasedLandscape{landscape: landscape{budget: 3, fails: map[string]error{testmatrix.PipelineNewClusterTest: broken}},
					phases: requiredPhases(false), dir: dir}
				if err := l.schedule(t, ""); !errors.Is(err, broken) {
					t.Fatalf("the run returned %v, want the failure", err)
				}
				if ran := l.countHeld(testmatrix.PipelineReusedNameTest) > 0; ran == left {
					t.Errorf("a later case ran = %t after a failure with a leftover = %t", ran, left)
				}
			})
		})
	}
}

// TestALeftoverIsNobodyElsesFault checks that a possible leftover makes a
// failure final even if the log also reports a previous release failure or a
// server shortage.
func TestALeftoverIsNobodyElsesFault(t *testing.T) {
	t.Parallel()
	exit := exec.Command("sh", "-c", "exit 1").Run()
	blame := "x_test.go:12: " + testmatrix.PreviousReleaseCreateFailed + " refused\n"
	short := "FAIL  full  no room for 2 more servers after 3h\n"
	for _, tc := range []struct {
		step   releaseStep
		log    string
		excuse error
		waits  bool
	}{
		{upgradeStep, blame, errPreviousReleaseCreate, false},
		{fixtureStep(stepRest), short, errHardwareCapacityInsufficient, true},
	} {
		if err := previousReleaseFailure(t.Context(), tc.step, strings.NewReader(tc.log), exit); !errors.Is(err, tc.excuse) {
			t.Fatalf("%s returned %v, so this shows nothing", tc.step.Step, err)
		}
		for _, marker := range []string{realapi.LostCreate, "cleanup didn't remove"} {
			for _, log := range []string{tc.log + "x_test.go:13: " + marker + "\n", "x_test.go:11: " + marker + "\n" + tc.log} {
				err := previousReleaseFailure(t.Context(), tc.step, strings.NewReader(log), exit)
				if errors.Is(err, tc.excuse) || !errors.Is(err, errHardwareLeftover) {
					t.Errorf("%s with %q returned %v", tc.step.Step, marker, err)
				}
				if row := failedHardwareRow(tc.step, err); row.Status != proofFailed || row.WaitingForHardware {
					t.Errorf("%s with %q is recorded as %+v", tc.step.Step, marker, row)
				}
			}
		}
	}
}
