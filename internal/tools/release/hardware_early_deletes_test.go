package main

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

var errServerMissing = errors.New("the pool didn't get its servers back")

// A deleted cluster that was creating can cost the pool its server, so nothing
// that needs one may come after it, however many servers are free.
func TestEarlyDeletesStartAfterAllOtherClusterWork(t *testing.T) {
	t.Parallel()
	for _, budget := range []int64{3, 30} {
		synctest.Test(t, func(t *testing.T) {
			l := &landscape{budget: budget}
			if err := l.run(t, ""); err != nil {
				t.Fatal(err)
			}
			early := l.find(t, testmatrix.PipelineEarlyDeleteTest)
			for _, run := range l.runs {
				if run.name != early.name && run.step.Step != stepSweep && early.start.Before(run.end) {
					t.Errorf("on %d servers the early deletes started before %s ended", budget, run.name)
				}
			}
		})
	}
}

// A resumed run still has the failed step's work ahead of it, so the early
// deletes wait for that run.
func TestAFailedStepLeavesTheEarlyDeletesToTheResumedRun(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		l := &landscape{budget: 3, fails: map[string]error{pipelineTestPrefix + "RetryWhileCreating": errors.New("broken")}}
		if err := l.run(t, ""); err == nil {
			t.Fatal("the run passed with a failed step")
		}
		if l.status(stepRest) != proofPassed || l.status(stepEarlyDeletes) != proofSkipped {
			t.Fatalf("recorded %+v, want rest passed and the early deletes skipped", l.rows)
		}
		l.fails, l.runs = nil, nil
		if err := l.run(t, stepPipelineRecovery); err != nil {
			t.Fatal(err)
		}
		if early := l.find(t, testmatrix.PipelineEarlyDeleteTest); early.start.Before(l.find(t, pipelineTestPrefix+"RetryWhileCreating").end) {
			t.Error("the early deletes started before the resumed step ended")
		}
	})
}

func TestAMissingServerLeavesNoProof(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		l := &landscape{budget: 3, fails: map[string]error{testmatrix.PipelineEarlyDeleteTest: errServerMissing}}
		if err := l.run(t, ""); !errors.Is(err, errServerMissing) {
			t.Fatalf("the run returned %v", err)
		}
		if l.status(stepEarlyDeletes) != proofFailed || l.status(stepSweep) != proofPassed {
			t.Errorf("recorded %+v, want the early deletes failed and a sweep after them", l.rows)
		}
		steps := fixtureHardwareSteps()
		if err := verifyHardwareReceipt(releaseReceipt{CapacitySource: fixtureCapacitySource, Steps: l.rows}, steps, "", "", true); err == nil {
			t.Error("a run that stopped early counts as proof")
		}
		left := slices.DeleteFunc(slices.Clone(l.rows), func(row releaseProofRow) bool { return row.Step == stepEarlyDeletes })
		if err := verifyHardwareReceipt(releaseReceipt{CapacitySource: fixtureCapacitySource, Steps: left}, steps, "", "", true); err == nil || !strings.Contains(err.Error(), stepEarlyDeletes) {
			t.Errorf("a receipt without the early deletes returned %v", err)
		}
	})
}

func TestExtraEarlyDeletesGoLastAndStopAtTheFirstFailure(t *testing.T) {
	f := newSetsFixture(t)
	if err := f.start(false); err != nil {
		t.Fatal(err)
	}
	f.calls()
	extra := fixtureExtraSteps(t)
	early := slices.DeleteFunc(slices.Clone(extra), func(step releaseStep) bool { return !deletesWhileCreating(step) })
	if len(early) < 3 {
		t.Fatalf("the extra set has only %v, so this shows no stop", early)
	}
	f.fail(early[1])
	if err := f.start(true); err == nil || !strings.Contains(err.Error(), stageName(early[1])) {
		t.Fatalf("the failed early delete returned %v", err)
	}
	calls := f.calls()
	first := slices.IndexFunc(calls, deletesWhileCreating)
	if first != len(extra)-len(early) {
		t.Fatalf("the first early delete is call %d of %v, want it after the %d other tests", first, calls, len(extra)-len(early))
	}
	if want := append(slices.Clone(early[:2]), releaseStep{hardwareTerraform, stepSweep}); !slices.Equal(calls[first:], want) {
		t.Errorf("the run ended with %v, want %v", calls[first:], want)
	}
}

// Extra early deletes are separate tests, so the runner has to keep them apart.
// Two at once could each cost a server before either one notices.
func TestEarlyDeletesNeverOverlap(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		l := &landscape{budget: 30}
		run := hardwareRun{runner: l, report: &strings.Builder{}, journal: func(releaseProofRow, error) error { return nil }}
		early := slices.DeleteFunc(fixtureExtraSteps(t), func(step releaseStep) bool { return !deletesWhileCreating(step) })
		run.performEarlyDeletes(t.Context(), early)
		if run.stopped != nil || len(l.runs) != len(early) {
			t.Fatalf("ran %v: %v", l.runs, run.stopped)
		}
		for i := 1; i < len(l.runs); i++ {
			if l.runs[i].overlaps(l.runs[i-1]) {
				t.Errorf("%v overlaps %v", l.runs[i].step, l.runs[i-1].step)
			}
		}
	})
}
