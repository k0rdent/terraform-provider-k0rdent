package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/hardwareturn"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

// wholeBudgetSteps need all three servers, and run before anything smaller.
var wholeBudgetSteps = []string{stepUpgradeWalkthroughs, stepRest}

// smallerCases follow them, in the order they start on three servers before storage.
var smallerCases = []string{
	testmatrix.PipelineNewClusterTest, pipelineTestPrefix + "AdoptBeforeDestroy", testmatrix.PipelineScaleFromZeroTest,
	pipelineTestPrefix + "RecoverAfterRunnerLoss", pipelineTestPrefix + "RetryWhileCreating", pipelineTestPrefix + "RetryAfterCreationSettles",
	pipelineTestPrefix + "DeleteWithARefusedVersion", testmatrix.PipelineReusedNameTest,
}

// startOrder lists run names in start order and omits the names in `without`.
func (l *landscape) startOrder(without ...string) []string {
	runs := slices.Clone(l.runs)
	slices.SortStableFunc(runs, func(a, b landscapeRun) int { return a.start.Compare(b.start) })
	var names []string
	for _, run := range runs {
		if !slices.Contains(without, run.name) {
			names = append(names, run.name)
		}
	}
	return names
}

// smallFirst returns the name of a smaller case with servers that started before
// a whole-budget case of the same pass.
func (l *landscape) smallFirst(t *testing.T) string {
	t.Helper()
	for _, whole := range wholeBudgetSteps {
		at := l.find(t, whole).start
		for _, run := range l.runs {
			early := run.step.Step == stepPreflight || run.step.Step == stepUpgrade
			if !early && !slices.Contains(wholeBudgetSteps, run.name) && run.nodes > 0 && run.start.Before(at) {
				return run.name
			}
		}
	}
	return ""
}

// The full order on three servers: the upgrade, then the cases that need all
// three, then the smaller ones with storage last, then the early deletes.
func TestWholeBudgetCasesRunFirst(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		l := &landscape{budget: 3}
		var report strings.Builder
		run := hardwareRun{runner: l, report: &report, journal: func(releaseProofRow, error) error { return nil }}
		if err := run.schedule(t.Context(), fixtureHardwareSteps(), ""); err != nil {
			t.Fatal(err)
		}
		for line := range strings.Lines(report.String()) {
			if strings.HasPrefix(line, "Planned order on 3 servers: ") {
				t.Log(strings.TrimSpace(line))
			}
		}
		want := slices.Concat([]string{stepPreflight, stepUpgrade, stepUpgradeWalkthroughs, stepRest}, smallerCases,
			[]string{stepStorage, testmatrix.PipelineEarlyDeleteTest, stepSweep})
		if got := l.startOrder(stepNetworks, pipelineTestPrefix+"SkipDestroyWhenNoClusterExists"); !slices.Equal(got, want) {
			t.Errorf("started %v, want %v", got, want)
		}
		if name := l.smallFirst(t); name != "" {
			t.Errorf("%s started before a case that needs every server", name)
		}
		early := l.find(t, testmatrix.PipelineEarlyDeleteTest)
		for _, run := range l.runs {
			if run.step.Step != stepSweep && run.name != early.name && run.end.After(early.start) {
				t.Errorf("an early delete started while %s still ran", run.name)
			}
		}
	})
}

func TestAResumedRunStartsWithTheWholeBudgetCases(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		broken := errors.New("broken")
		l := &landscape{budget: 3, fails: map[string]error{
			stepUpgradeWalkthroughs: broken, stepRest: broken, stepStorage: broken, pipelineTestPrefix + "AdoptBeforeDestroy": broken}}
		if err := l.run(t, ""); !errors.Is(err, broken) {
			t.Fatal(err)
		}
		if l.status(stepPipelineShared) != proofPassed || l.status(stepPipelineTokens) != proofPassed {
			t.Fatalf("the smaller steps didn't run after the failures: %+v", l.rows)
		}
		l.fails, l.runs = nil, nil
		if err := l.run(t, stepPipelineCore); err != nil {
			t.Fatal(err)
		}
		want := []string{stepPreflight, stepUpgrade, stepUpgradeWalkthroughs, stepRest, pipelineTestPrefix + "AdoptBeforeDestroy", stepStorage,
			testmatrix.PipelineEarlyDeleteTest, stepSweep}
		if got := l.startOrder(); !slices.Equal(got, want) {
			t.Errorf("the resumed run started %v, want %v", got, want)
		}
	})
}

// If the previous release can't create its cluster, the core workflow holds the
// gate. The cases that need every server come right after it.
func TestWholeBudgetCasesFollowTheCoreGate(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		l := &landscape{budget: 3, fails: map[string]error{stepUpgrade: errPreviousReleaseCreate}}
		if err := l.run(t, ""); !errors.Is(err, errPreviousReleaseCreate) {
			t.Fatal(err)
		}
		got := l.startOrder(stepNetworks, pipelineTestPrefix+"SkipDestroyWhenNoClusterExists")
		core := pipelineTestPrefix + "AdoptBeforeDestroy"
		if want := []string{stepPreflight, stepUpgrade, core, stepUpgradeWalkthroughs, stepRest}; !slices.Equal(got[:5], want) {
			t.Errorf("started %v, want first %v", got, want)
		}
		if tries, last := slices.Index(got[2:], stepUpgrade), got[len(got)-2]; tries < 0 || last != stepUpgrade {
			t.Errorf("the unproven upgrade wasn't tried again after everything else: %v", got)
		}
	})
}

// gatedLandscape opens the gate while the upgrade still holds its server.
type gatedLandscape struct {
	*landscape
	desk *hardwareturn.Desk
}

func (g gatedLandscape) cases(ctx context.Context, step releaseStep) ([]hardwareCase, error) {
	cases, err := g.landscape.cases(ctx, step)
	if step.Step == stepUpgrade {
		cases[0].desk = g.desk
	}
	return cases, err
}

// The upgrade leaves two servers free once its gate is open. A smaller case that
// took them would keep the larger one waiting for longer.
func TestNothingSmallerSlipsInWhileAWholeBudgetCaseWaits(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := hardwareturn.At(dir).PassGate(); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		l := &landscape{budget: 3}
		pool := hardwarePool{runner: gatedLandscape{l, &hardwareturn.Desk{Dir: dir}}, report: io.Discard, keepGoing: true, gates: slices.Clone(gateStages),
			journal: func(releaseProofRow, error) error { return nil }}
		pool.run(t.Context(), []releaseStep{fixtureStep(stepUpgrade), fixtureStep(stepNetworks), fixtureStep(stepPipelineCore),
			fixtureStep(stepPipelineRecovery), fixtureStep(stepUpgradeWalkthroughs), fixtureStep(stepRest)})
		if err := errors.Join(pool.stopped, pool.failed); err != nil {
			t.Fatal(err)
		}
		if name := l.smallFirst(t); name != "" {
			t.Errorf("%s took servers that a larger case waited for", name)
		}
	})
}

// shortLandscape has as many servers as total says, and counts those in use.
type shortLandscape struct {
	*landscape
	total func() int64
	used  *atomic.Int64
}

func (s shortLandscape) cases(ctx context.Context, step releaseStep) ([]hardwareCase, error) {
	cases, err := s.landscape.cases(ctx, step)
	for i, c := range cases {
		cases[i].run = func(ctx context.Context) (string, error) {
			s.used.Add(c.nodes)
			defer s.used.Add(-c.nodes)
			return c.run(ctx)
		}
	}
	return cases, err
}

func (s shortLandscape) capacity(context.Context, bool) (hardwareCapacity, error) {
	pool := hardwarePoolCapacity{Required: s.budget, Free: s.total() - s.used.Load()}
	var err error
	if pool.Free < pool.Required {
		err = errHardwareCapacityInsufficient
	}
	return hardwareCapacity{Budget: s.budget, Pools: []hardwarePoolCapacity{pool}}, err
}

// With a server missing, the smaller cases run on the two that are left. The
// larger ones wait at the end again, and run if it comes back.
func TestSmallerCasesRunWhenAServerIsMissing(t *testing.T) {
	t.Parallel()
	const forGood, afterThem = 0, time.Duration(-1)
	for name, back := range map[string]time.Duration{"for good": forGood, "until the small cases ran": afterThem, "while they run": 10 * time.Hour, "for an hour": 5 * time.Hour} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				var report bytes.Buffer
				begin := time.Now()
				l := &landscape{budget: 3}
				total := func() int64 {
					l.mu.Lock()
					defer l.mu.Unlock()
					returned := back > 0 && time.Since(begin) >= back
					if back == afterThem {
						returned = !slices.ContainsFunc(smallerCases, func(name string) bool {
							return !slices.ContainsFunc(l.runs, func(run landscapeRun) bool { return run.name == name })
						})
					}
					if len(l.runs) < 2 || returned {
						return 3
					}
					return 2
				}
				kept := hardwareReleaseDriver{steps: fixtureHardwareSteps()}
				run := hardwareRun{runner: shortLandscape{l, total, new(atomic.Int64)}, report: &lockedWriter{w: &report}, journal: func(row releaseProofRow, _ error) error {
					kept.keepRow(row)
					return nil
				}}
				err := run.schedule(t.Context(), kept.steps, "")
				l.rows = kept.progress.Receipt.Steps
				for _, step := range []string{stepPipelineCore, stepPipelineShared, stepPipelineRecovery, stepPipelineTokens, stepPipelineScale, stepStorage} {
					if l.status(step) != proofPassed {
						t.Errorf("%s is %s, want a pass on the two servers left", step, l.status(step))
					}
				}
				if back != forGood {
					if err != nil || l.status(stepRest) != proofPassed || l.status(stepUpgradeWalkthroughs) != proofPassed {
						t.Errorf("with the server back after %s: %v, %+v", back, err, l.rows)
					}
					first := l.find(t, stepUpgradeWalkthroughs).start
					if l.find(t, stepStorage).start.Before(l.find(t, stepRest).end) {
						t.Error("storage started before the deferred whole-budget cases ran")
					}
					before, after := 0, 0
					for _, run := range l.runs {
						if run.step.Step != stepStorage && (run.nodes == 1 || run.nodes == 2) {
							if run.start.Before(first) {
								before++
							} else {
								after++
							}
						}
					}
					// The upgrade always comes before, and the early deletes after.
					if (before > 1) != (back != 5*time.Hour) || (after > 1) != (back != afterThem) {
						t.Errorf("with the server back after %s, %d smaller cases ran before the larger ones and %d after", back, before, after)
					}
					return
				}
				if !errors.Is(err, errHardwareCapacityInsufficient) || l.status(stepUpgradeWalkthroughs) != proofFailed || l.status(stepRest) != proofFailed {
					t.Errorf("without the server: %v, %+v", err, l.rows)
				}
				for _, want := range []string{
					"upgrade-walkthroughs, rest need more servers than the 2 that are free",
					"upgrade-walkthroughs didn't run.", "rest didn't run.",
				} {
					if !strings.Contains(report.String(), want) {
						t.Errorf("the report doesn't say %q:\n%s", want, report.String())
					}
				}
			})
		})
	}
}

// An early delete that starts while a server is missing can't tell whether it lost
// one. So only the steps behind the gate do without the whole pool.
func TestOnlyTheGatedStepsStartWithAServerMissing(t *testing.T) {
	t.Parallel()
	for _, gated := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			short := shortLandscape{&landscape{budget: 3}, func() int64 { return 2 }, new(atomic.Int64)}
			p := hardwarePool{runner: short, report: io.Discard, ledger: &usageLedger{}, keepGoing: gated,
				waiting: []pooledCase{{hardwareCase: hardwareCase{name: "case", nodes: 1}, step: &pooledStep{}}}}
			begin := time.Now()
			err := p.measure(t.Context())
			if gated && (err != nil || time.Since(begin) != 0) || !gated && (!errors.Is(err, errHardwareCapacityInsufficient) || time.Since(begin) < serverWait) {
				t.Errorf("behind the gate = %t: %v after %s", gated, err, time.Since(begin))
			}
		})
	}
}

// With nothing running and every server back, a case set aside comes first again.
func TestAnIdleRunTakesTheWholeBudgetCaseBack(t *testing.T) {
	t.Parallel()
	for free, want := range map[int64]string{2: "small", 3: "whole"} {
		synctest.Test(t, func(t *testing.T) {
			short := shortLandscape{&landscape{budget: 3}, func() int64 { return free }, new(atomic.Int64)}
			step := &pooledStep{}
			p := hardwarePool{runner: short, report: io.Discard, ledger: &usageLedger{}, keepGoing: true, waiting: []pooledCase{
				{hardwareCase: hardwareCase{name: "small", nodes: 1}, step: step},
				{hardwareCase: hardwareCase{name: "whole", nodes: 3}, step: step, place: 1, aside: true}}}
			if err := p.measure(t.Context()); err != nil || p.waiting[0].name != want {
				t.Errorf("with %d servers free: %v, next is %s, want %s", free, err, p.waiting[0].name, want)
			}
		})
	}
}

// A case that somebody else's server crowded out still comes before the smaller
// ones, and gets its full wait again after them.
func TestACrowdedOutWholeBudgetCaseKeepsItsPlace(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		step := func(name string) *pooledStep { return &pooledStep{releaseStep: releaseStep{hardwareTerraform, name}} }
		small := pooledCase{hardwareCase: hardwareCase{name: "small", nodes: 1}, step: step(stepStorage)}
		whole := pooledCase{hardwareCase: hardwareCase{name: "whole", nodes: 1, peak: 3}, step: step(stepRest), place: 1}
		p := hardwarePool{report: io.Discard, ledger: &usageLedger{}, limit: 3, waiting: []pooledCase{small}}
		if err := p.waitAgain(whole, errQuotaRefused); err != nil || p.waiting[0].name != "whole" || p.waiting[0].refused.IsZero() {
			t.Fatalf("waiting %+v, %v, want the crowded out case first", p.waiting, err)
		}
		if p.mayStart(small, false) || !p.mayStart(whole, false) {
			t.Error("a smaller case may take the servers it waits for")
		}
		if !p.setAside(2) || p.waiting[0].name != "small" || !p.waiting[1].refused.IsZero() || !p.mayStart(small, false) {
			t.Errorf("after its wait: %+v, want the smaller case first and a new wait for the larger", p.waiting)
		}
	})
}

// A growth waits as long as the run's own cases hold the servers it needs.
func TestAGrowthDoesNotTimeOutOnTheRunsOwnServers(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		grows := &activeCase{pooledCase: pooledCase{hardwareCase: hardwareCase{name: "grows", nodes: 1, peak: 2}}, holds: 1, short: time.Now()}
		beside := &activeCase{pooledCase: pooledCase{hardwareCase: hardwareCase{name: "beside", nodes: 1}}, holds: 1}
		p := hardwarePool{report: io.Discard, ledger: &usageLedger{}, limit: 3, active: []*activeCase{grows, beside}}
		p.giveUp(grows, 1)
		if !grows.short.IsZero() {
			t.Error("the wait counts while another case of the run holds a server")
		}
	})
}

func TestTheRunPrintsItsOrder(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var report bytes.Buffer
		run := hardwareRun{runner: &landscape{budget: 3}, report: &lockedWriter{w: &report}, journal: func(releaseProofRow, error) error { return nil }}
		if err := run.schedule(t.Context(), fixtureHardwareSteps(), ""); err != nil {
			t.Fatal(err)
		}
		want := "Planned order on 3 servers: upgrade (1), upgrade-walkthroughs (3), rest (3), "
		if got := report.String(); strings.Count(got, "Planned order") != 1 || !strings.Contains(got, want) || !strings.Contains(got, "early deletes come last") {
			t.Errorf("the report doesn't start with %q:\n%s", want, got)
		}
	})
}
