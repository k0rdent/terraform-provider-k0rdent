package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/hardwareturn"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

// clusterPhase is a stretch of a case's cluster on a landscape.
type clusterPhase struct {
	hours float64
	nodes int64
	gate  bool // the case passes its gate at the end
}

// phasedLandscape plays each case's clusters on virtual time, asks for servers
// as the tests do, and keeps what every cluster held and when.
type phasedLandscape struct {
	landscape
	phases map[string][]clusterPhase
	dir    string
	freed  time.Duration // how long the landscape needs to return servers
	broken func() int64  // servers that are gone, if any

	spoilGates bool // no gate can be read

	seen  sync.Mutex
	held  []landscapeRun
	books map[string]int64 // what each running cluster has on the quota
	late  []landscapeRun   // what clusters gave back, with its end
}

// book sets a cluster's node count to nodes. After freed, the quota stops
// counting the released nodes.
func (l *phasedLandscape) book(name string, nodes int64) {
	l.seen.Lock()
	defer l.seen.Unlock()
	if l.books == nil {
		l.books = map[string]int64{}
	}
	if back := l.books[name] - nodes; back > 0 {
		l.late = append(l.late, landscapeRun{nodes: back, end: time.Now().Add(l.freed)})
	}
	if l.books[name] = nodes; nodes == 0 {
		delete(l.books, name)
	}
}

func (l *phasedLandscape) usage(context.Context) (projectUsage, error) {
	l.seen.Lock()
	defer l.seen.Unlock()
	u := nothingUsed()
	for name, nodes := range l.books {
		u.clusters = append(u.clusters, projectCluster{uid: name, nodes: nodes})
		*u.used += nodes
	}
	for _, back := range l.late {
		if time.Now().Before(back.end) {
			*u.used += back.nodes
		}
	}
	return u, nil
}

func (l *phasedLandscape) cases(ctx context.Context, step releaseStep) ([]hardwareCase, error) {
	cases, err := l.landscape.cases(ctx, step)
	for i := range cases {
		c := &cases[i]
		phases := l.phases[c.name]
		if phases == nil {
			return nil, fmt.Errorf("no phases for %s", c.name)
		}
		c.nodes, c.peak = phases[0].nodes, 0
		for _, phase := range phases {
			c.peak = max(c.peak, phase.nodes)
		}
		// A test asks for its servers in a directory the runner made.
		if err = (&hardwareReleaseDriver{directory: l.dir}).openDesk(c); err != nil {
			return nil, err
		}
		if l.spoilGates { // a link to itself can't be followed
			if err = os.Symlink("gate-passed", c.desk.Dir+"/gate-passed"); err != nil {
				return nil, err
			}
		}
		c.made = func() ([]string, error) { return []string{c.name}, nil }
		c.run = func(ctx context.Context) (string, error) {
			return fixtureNote(step.Step), l.play(ctx, step, c, phases)
		}
	}
	return cases, err
}

func (l *phasedLandscape) play(ctx context.Context, step releaseStep, c *hardwareCase, phases []clusterPhase) error {
	turn := hardwareturn.At(c.desk.Dir)
	level := phases[0].nodes
	defer l.book(c.name, 0)
	var refused error
	for _, phase := range phases {
		if phase.nodes > level {
			err := turn.Grow(ctx)
			if errors.Is(err, hardwareturn.ErrRefused) {
				refused = err // the scale fails, and the test goes on to its destroy
				continue
			}
			if err != nil {
				return err
			}
		}
		l.book(c.name, max(level, phase.nodes))
		start := time.Now()
		<-time.After(time.Duration(phase.hours * float64(time.Hour)))
		l.seen.Lock()
		l.held = append(l.held, landscapeRun{step: step, name: c.name, nodes: max(level, phase.nodes), start: start, end: time.Now()})
		l.seen.Unlock()
		if phase.nodes < level {
			l.book(c.name, phase.nodes)
			if err := turn.Shrink(); err != nil {
				return err
			}
		}
		if phase.gate && !l.spoilGates {
			if err := turn.PassGate(); err != nil {
				return err
			}
		}
		level = phase.nodes
	}
	return errors.Join(refused, l.fails[c.name])
}

// capacity is what no cluster holds, and servers come back late.
func (l *phasedLandscape) capacity(context.Context, bool) (hardwareCapacity, error) {
	l.seen.Lock()
	defer l.seen.Unlock()
	free := l.budget
	for _, back := range l.late {
		if time.Now().Before(back.end) {
			free -= back.nodes
		}
	}
	if l.broken != nil {
		free -= l.broken()
	}
	return hardwareCapacity{Budget: l.budget, Pools: []hardwarePoolCapacity{{Required: l.budget, Free: max(0, free)}}}, nil
}

func (l *phasedLandscape) mostHeld() int64 {
	l.runs = l.held
	return l.peak()
}

// requiredPhases models the required set's clusters. For each phase, typical
// and slow durations are in hours. They use earlier measurements where
// available and estimates otherwise.
func requiredPhases(slow bool) map[string][]clusterPhase {
	create, worker, remove, add, drop, short := 55./60, 1.9, 40./60, 2.0, 0.3, 0.05
	if slow {
		create, worker, remove, add, drop, short = 2.5, 3.0, 128./60, 2.5, 0.5, 0.3
	}
	one := []clusterPhase{{create, 1, false}, {0.1, 1, true}, {remove, 1, false}}
	return map[string][]clusterPhase{
		stepPreflight: {{0.01, 0, false}},
		stepUpgrade:   {{create + 0.25, 1, true}, {add, 2, false}, {drop, 1, false}, {0.15 + remove, 1, false}},
		stepNetworks:  {{0.2, 0, false}},
		pipelineTestPrefix + "AdoptBeforeDestroy":             one,
		testmatrix.PipelineNewClusterTest:                     {{create + 1.3, 1, false}, {add, 2, false}, {drop, 1, false}, {remove, 1, false}},
		pipelineTestPrefix + "RecoverAfterRunnerLoss":         one,
		pipelineTestPrefix + "RetryWhileCreating":             one,
		pipelineTestPrefix + "RetryAfterCreationSettles":      one,
		pipelineTestPrefix + "DeleteWithARefusedVersion":      one,
		testmatrix.PipelineReusedNameTest:                     {{2 * (create + remove), 1, false}},
		pipelineTestPrefix + "SkipDestroyWhenNoClusterExists": {{0.01, 0, false}},
		testmatrix.PipelineScaleFromZeroTest:                  {{create + add + drop + remove, 2, false}},
		stepUpgradeWalkthroughs:                               {{create + 0.1, 1, false}, {create + 0.1 + remove, 3, false}},
		stepStorage:                                           {{worker + 0.2 + remove + 0.4, 2, false}},
		testmatrix.PipelineEarlyDeleteTest:                    {{6 * short, 1, false}},
		stepRest:                                              {{create + remove + worker + add + remove + 0.4, 3, false}},
	}
}

func TestTheWholeRunNeverHoldsMoreThanThreeServers(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		slow  bool
		freed time.Duration
	}{{"typical", false, 0}, {"slow", true, 0}, {"servers come back late", false, 20 * time.Minute}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			synctest.Test(t, func(t *testing.T) {
				begin := time.Now()
				l := &phasedLandscape{landscape: landscape{budget: 3}, phases: requiredPhases(tc.slow), dir: dir, freed: tc.freed}
				if err := l.schedule(t, ""); err != nil {
					t.Fatal(err)
				}
				if peak := l.mostHeld(); peak != 3 {
					t.Errorf("the clusters held up to %d servers, want all 3 and no more", peak)
				}
				gate := l.phaseEnd(stepUpgrade, 0)
				for _, run := range l.held {
					if run.nodes > 0 && run.name != stepUpgrade && run.start.Before(gate) {
						t.Errorf("%s held servers before the upgrade passed its gate", run.name)
					}
				}
				for _, step := range []string{stepUpgrade, testmatrix.PipelineNewClusterTest, stepUpgradeWalkthroughs} {
					if want := len(l.phases[step]); l.countHeld(step) != want {
						t.Errorf("%s went through %d phases, want %d", step, l.countHeld(step), want)
					}
				}
				for _, run := range l.held {
					if run.nodes > 0 {
						t.Logf("%5.1f to %5.1f  %d  %s", run.start.Sub(begin).Hours(), run.end.Sub(begin).Hours(), run.nodes, run.name)
					}
				}
				t.Logf("%s: %.1f hours on three servers", tc.name, l.held[len(l.held)-1].end.Sub(begin).Hours())
			})
		})
	}
}

func (l *phasedLandscape) countHeld(name string) int {
	n := 0
	for _, run := range l.held {
		if run.name == name {
			n++
		}
	}
	return n
}

func (l *phasedLandscape) phaseEnd(name string, phase int) time.Time {
	for _, run := range l.held {
		if run.name == name {
			if phase == 0 {
				return run.end
			}
			phase--
		}
	}
	return time.Time{}
}

func (l *phasedLandscape) schedule(t *testing.T, from string) error {
	t.Helper()
	return l.scheduleUntil(t.Context(), from)
}

func (l *phasedLandscape) scheduleUntil(ctx context.Context, from string) error {
	kept := hardwareReleaseDriver{steps: fixtureHardwareSteps()}
	run := hardwareRun{runner: l, report: io.Discard, journal: func(row releaseProofRow, _ error) error {
		row.started = time.Time{}
		kept.keepRow(row)
		return nil
	}}
	err := run.schedule(ctx, kept.steps, from)
	l.rows = kept.progress.Receipt.Steps
	return err
}

// TestTheGateDecidesWhatAnUpgradeFailureStops checks that an upgrade failure
// blocks other clusters from acquiring servers only if the gate hasn't opened
// yet.
func TestTheGateDecidesWhatAnUpgradeFailureStops(t *testing.T) {
	t.Parallel()
	broken := errors.New("the destroy plan sent a write")
	for _, passed := range []bool{true, false} {
		t.Run(fmt.Sprintf("gate passed %t", passed), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			synctest.Test(t, func(t *testing.T) {
				phases := requiredPhases(false)
				phases[stepUpgrade] = slices.Clone(phases[stepUpgrade])
				phases[stepUpgrade][0].gate = passed
				l := &phasedLandscape{landscape: landscape{budget: 3, fails: map[string]error{stepUpgrade: broken}}, phases: phases, dir: dir}
				if err := l.schedule(t, ""); !errors.Is(err, broken) {
					t.Fatalf("the run returned %v, want the upgrade's failure", err)
				}
				if l.status(stepUpgrade) != proofFailed {
					t.Errorf("the failed upgrade is recorded as %s", l.status(stepUpgrade))
				}
				if ran := l.countHeld(stepRest) > 0; ran != passed {
					t.Errorf("rest ran = %t, want %t", ran, passed)
				}
			})
		})
	}
}

// TestGrowingClustersNeverWaitForEachOther checks that two clusters holding one
// server each can both grow. Giving the last server to a third cluster would
// prevent either from growing.
func TestGrowingClustersNeverWaitForEachOther(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		grows := []clusterPhase{{1, 1, false}, {2, 2, false}, {1, 1, false}}
		l := &phasedLandscape{landscape: landscape{budget: 3}, dir: dir, phases: map[string][]clusterPhase{}}
		steps := []releaseStep{{hardwareTerraform, stepStorage}, {hardwareTerraform, stepUpgradeWalkthroughs}, {hardwareTerraform, stepRest}}
		for _, step := range steps {
			l.phases[step.Step] = grows
		}
		pool := hardwarePool{runner: l, report: io.Discard, journal: func(releaseProofRow, error) error { return nil }}
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Hour)
		defer cancel()
		pool.run(ctx, steps)
		if pool.stopped != nil || len(l.held) != 9 {
			t.Fatalf("the clusters got through %d of 9 phases: %v", len(l.held), pool.stopped)
		}
		if peak := l.mostHeld(); peak > 3 {
			t.Errorf("held %d servers", peak)
		}
	})
}

// Two servers break once the upgrade has passed its gate. The upgrade can't
// grow then, and has to fail its scale and let the next cluster have the server
// it gives back.
func TestAGrowthWithoutAServerGivesUp(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		phases := requiredPhases(false)
		l := &phasedLandscape{landscape: landscape{budget: 3}, phases: phases, dir: dir}
		l.broken = func() int64 {
			switch n := l.countHeld(stepUpgrade); {
			case n == 0:
				return 0
			case n < len(phases[stepUpgrade])-1:
				return 3 // the third one runs the upgrade's cluster
			}
			return 2
		}
		begin := time.Now()
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Hour)
		defer cancel()
		if err := l.scheduleUntil(ctx, ""); !errors.Is(err, hardwareturn.ErrRefused) {
			t.Fatalf("the run returned %v, want the refused growth", err)
		}
		end := l.phaseEnd(stepUpgrade, l.countHeld(stepUpgrade)-1).Sub(begin).Hours()
		if want := phases[stepUpgrade][0].hours + serverWait.Hours() + phases[stepUpgrade][2].hours + phases[stepUpgrade][3].hours; end < want || end > want+0.1 {
			t.Errorf("the upgrade ended after %.2f hours, want about %.2f with three hours of waiting", end, want)
		}
		if core := pipelineTestPrefix + "AdoptBeforeDestroy"; l.countHeld(core) != len(phases[core]) {
			t.Errorf("the core workflow went through %d phases, want %d", l.countHeld(core), len(phases[core]))
		}
	})
}

// The server a cluster waits for is in use by another one of the run. That can
// take hours, and says nothing about the landscape.
func TestAGrowthWaitsForAnotherClustersServer(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		l := &phasedLandscape{landscape: landscape{budget: 3}, dir: dir, phases: map[string][]clusterPhase{
			stepStorage:             {{1, 1, false}, {5, 2, false}, {1, 1, false}},
			stepUpgradeWalkthroughs: {{1.2, 1, false}, {1, 2, false}, {1, 1, false}},
			stepNetworks:            {{9, 1, false}},
		}}
		steps := []releaseStep{{hardwareTerraform, stepStorage}, {hardwareTerraform, stepUpgradeWalkthroughs}, {hardwareTerraform, stepNetworks}}
		pool := hardwarePool{runner: l, report: io.Discard, journal: func(releaseProofRow, error) error { return nil }}
		pool.run(t.Context(), steps)
		if pool.stopped != nil || len(l.held) != 7 {
			t.Fatalf("the clusters got through %d of 7 phases: %v", len(l.held), pool.stopped)
		}
		if waited := l.phaseEnd(stepUpgradeWalkthroughs, 1).Sub(l.phaseEnd(stepUpgradeWalkthroughs, 0)).Hours() - 1; waited < 4 {
			t.Errorf("the second cluster waited %.1f hours for its server, want most of the first one's 5", waited)
		}
		if peak := l.mostHeld(); peak > 3 {
			t.Errorf("held %d servers", peak)
		}
	})
}

func TestGrowthWaitsWhenAResultIsCollectedAfterAReadingAtTheSameTime(t *testing.T) {
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		step := &pooledStep{releaseStep: coreStep, left: 2, running: 2}
		grow := &activeCase{pooledCase: pooledCase{hardwareCase: hardwareCase{name: "grow", nodes: 1, peak: 2,
			desk: &hardwareturn.Desk{Dir: dir}, made: func() ([]string, error) { return []string{"grow"}, nil }}, step: step},
			holds: 1, request: &hardwareturn.Request{Peak: true}}
		end := &activeCase{pooledCase: pooledCase{hardwareCase: hardwareCase{name: "end", nodes: 1,
			made: func() ([]string, error) { return []string{"end"}, nil }}, step: step, place: 1},
			holds: 1, cancel: func() {}}
		l := &countedLandscape{landscape: landscape{budget: 2}, used: 2,
			clusters: []projectCluster{{uid: "grow", nodes: 1}, {uid: "end", nodes: 1}}}
		p := hardwarePool{runner: l, report: io.Discard, ledger: &usageLedger{}, limit: 2, running: 2,
			active: []*activeCase{grow, end}, results: make(chan pooledResult, 1)}
		p.recheck = time.Now().Add(capacityRecheck)
		p.spare = p.observe(ctx)
		// The reading counted the finishing case's node as one it still held.
		// Its result arrives in the same clock tick, while quota still counts it.
		l.clusters = l.clusters[:1]
		p.results <- pooledResult{pooledCase: end.pooledCase}
		p.collectReady(ctx)
		if !p.growWaiting(ctx) || grow.holds != 1 {
			t.Fatalf("growth was granted while the quota still counted %d of %d nodes", l.used, p.limit)
		}
	})
}

// A growth waits as long as the run's own servers are being released, and then
// three hours for the pool.
func TestAGrowthClockStartsAfterTheLastRelease(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		empty   time.Duration
		refused bool
	}{{150 * time.Minute, false}, {200 * time.Minute, true}} {
		dir := t.TempDir()
		synctest.Test(t, func(t *testing.T) {
			const lag = 90 * time.Minute
			begin := time.Now()
			l := &phasedLandscape{landscape: landscape{budget: 3}, dir: dir, freed: lag, phases: map[string][]clusterPhase{
				stepStorage:  {{1, 1, false}, {1, 2, false}, {1, 1, false}},
				stepNetworks: {{0.9, 2, false}},
			}}
			l.broken = func() int64 {
				if since := time.Since(begin); since > 54*time.Minute && since < 54*time.Minute+lag+tc.empty {
					return 3
				}
				return 0
			}
			pool := hardwarePool{runner: l, report: io.Discard, journal: func(releaseProofRow, error) error { return nil }}
			pool.run(t.Context(), []releaseStep{{hardwareTerraform, stepStorage}, {hardwareTerraform, stepNetworks}})
			if refused := errors.Is(pool.stopped, hardwareturn.ErrRefused); refused != tc.refused || !refused && pool.stopped != nil {
				t.Errorf("after %s of releasing and %s without a free server the growth ended with %v, want a refusal = %t", lag, tc.empty, pool.stopped, tc.refused)
			}
		})
	}
}
