package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

// landscape is a fake one on virtual time. Each case holds its nodes for a
// while, and the landscape keeps when each one started and ended.
type landscape struct {
	budget int64
	free   func() int64
	nodes  map[string]int64
	names  map[string]string
	fails  map[string]error
	saved  map[releaseStep][]string
	rows   []releaseProofRow

	mu   sync.Mutex
	runs []landscapeRun
}

type landscapeRun struct {
	step       releaseStep
	name       string
	nodes      int64
	start, end time.Time
	stopped    error
}

// fixtureWholeSteps is what the steps outside the pipeline suite hold.
var fixtureWholeSteps = map[string]int64{
	stepPreflight: 3, stepUpgrade: 1, stepUpgradeWalkthroughs: 3, stepStorage: 2, stepRest: 3, stepNetworks: 0,
}

func fixturePools(controlPlane int32) []k0rdent.ClusterTypeNodePool {
	return []k0rdent.ClusterTypeNodePool{
		{Id: "control-plane", Role: k0rdent.NodePoolRoleControlPlane, NodeCountDefault: &controlPlane},
		{Id: "workers", Role: k0rdent.NodePoolRoleWorker, NodeCountMin: new(int32), NodeCountDefault: new(int32)},
	}
}

func (l *landscape) cases(_ context.Context, step releaseStep) ([]hardwareCase, error) {
	tests := hardwareStepTests(step.Step)
	if len(tests) == 0 {
		tests = []string{step.Step}
	}
	var cases []hardwareCase
	for _, name := range tests {
		if slices.Contains(l.saved[step], name) {
			continue
		}
		nodes, known := l.nodes[name]
		if !known {
			nodes, known = fixtureWholeSteps[name]
		}
		if !known {
			var err error
			if nodes, err = hardwareTestNodes(fixturePools(1), env{"ACC_REAL_WORKER_POOL": "workers"}, name); err != nil {
				return nil, err
			}
		}
		cases = append(cases, hardwareCase{name: name, nodes: nodes, cluster: l.names[name], runsLast: step.Step == stepStorage,
			run: func(ctx context.Context) (string, error) {
				return fixtureNote(step.Step), l.hold(ctx, step, name, nodes)
			}})
	}
	return cases, nil
}

// hold keeps a case's nodes for one to three hours, depending on its name.
func (l *landscape) hold(ctx context.Context, step releaseStep, name string, nodes int64) error {
	start := time.Now()
	<-time.After(time.Duration(60+len(name)%3*60) * time.Minute)
	l.mu.Lock()
	defer l.mu.Unlock()
	l.runs = append(l.runs, landscapeRun{step: step, name: name, nodes: nodes, start: start, end: time.Now(), stopped: ctx.Err()})
	return l.fails[name]
}

func (l *landscape) capacity(context.Context, bool) (hardwareCapacity, error) {
	free := l.budget
	if l.free != nil {
		free = l.free()
	}
	return hardwareCapacity{Budget: l.budget, Pools: []hardwarePoolCapacity{{Required: l.budget, Free: free}}}, nil
}

// usage simulates a project that stops counting a case's servers as soon as the
// case releases them.
func (l *landscape) usage(context.Context) (projectUsage, error) { return nothingUsed(), nil }

func nothingUsed() projectUsage { return projectUsage{at: time.Now(), used: new(int64)} }

func (l *landscape) passed(step releaseStep, name string) error {
	if l.saved == nil {
		l.saved = map[releaseStep][]string{}
	}
	l.saved[step] = append(l.saved[step], name)
	return nil
}

func (l *landscape) sweep(ctx context.Context, step releaseStep) error {
	return l.hold(ctx, step, step.Step, 0)
}

func (l *landscape) run(t *testing.T, from string) error {
	t.Helper()
	previous := slices.Clone(l.rows)
	kept := hardwareReleaseDriver{steps: fixtureHardwareSteps()}
	kept.progress.Receipt.Steps = l.rows
	run := hardwareRun{previous: previous, runner: l, report: io.Discard, journal: func(row releaseProofRow, _ error) error {
		row.started = time.Time{}
		kept.keepRow(row)
		return nil
	}}
	err := run.schedule(t.Context(), kept.steps, from)
	l.rows = kept.progress.Receipt.Steps
	return err
}

func (l *landscape) status(name string) string {
	for _, row := range l.rows {
		if row.Step == name {
			return row.Status
		}
	}
	return ""
}

func (l *landscape) find(t *testing.T, name string) landscapeRun {
	t.Helper()
	i := slices.IndexFunc(l.runs, func(run landscapeRun) bool { return run.name == name })
	if i < 0 {
		t.Fatalf("%s never ran", name)
	}
	return l.runs[i]
}

// peak is the most nodes held at once, counted from the runs themselves.
func (l *landscape) peak() int64 {
	var most int64
	for _, at := range l.runs {
		var held int64
		for _, run := range l.runs {
			if !run.start.After(at.start) && run.end.After(at.start) {
				held += run.nodes
			}
		}
		most = max(most, held)
	}
	return most
}

func (run landscapeRun) overlaps(other landscapeRun) bool {
	return run.start.Before(other.end) && other.start.Before(run.end)
}

func requiredCaseNames() []string {
	var names []string
	for _, step := range fixtureHardwareSteps() {
		if tests := hardwareStepTests(step.Step); len(tests) != 0 {
			names = append(names, tests...)
		} else {
			names = append(names, step.Step)
		}
	}
	return names
}

func TestRequiredSetFillsItsBudgetAndNeverExceedsIt(t *testing.T) {
	t.Parallel()
	for _, budget := range []int64{3, 4, 6} {
		t.Run(fmt.Sprint(budget), func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				l := &landscape{budget: budget}
				if err := l.run(t, ""); err != nil {
					t.Fatal(err)
				}
				if peak := l.peak(); peak != budget {
					t.Errorf("held up to %d nodes, want all %d and no more", peak, budget)
				}
				var ran []string
				for _, run := range l.runs {
					ran = append(ran, run.name)
				}
				slices.Sort(ran)
				if want := slices.Sorted(slices.Values(requiredCaseNames())); !slices.Equal(ran, want) {
					t.Errorf("ran %v, want each of %v once", ran, want)
				}
				if err := verifyHardwareReceipt(releaseReceipt{CapacitySource: fixtureCapacitySource, Steps: l.rows}, fixtureHardwareSteps(), "", "", false); err != nil {
					t.Errorf("the receipt of steps that ended out of order was refused: %v", err)
				}
			})
		})
	}
}

func TestATwoNodeCaseRunsBesideAnotherStepsOneNodeCase(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		l := &landscape{budget: 3}
		if err := l.run(t, ""); err != nil {
			t.Fatal(err)
		}
		for _, two := range l.runs {
			for _, one := range l.runs {
				if two.nodes == 2 && one.nodes == 1 && two.step != one.step && two.overlaps(one) {
					return
				}
			}
		}
		t.Error("no two-node case ran beside a one-node case of another step")
	})
}

// Three one-node cases beside each other would leave the two-node cases to run
// alone later. Storage has its own reason to wait.
func TestOneNodeCasesFillTheSpaceBesideLargerOnes(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		l := &landscape{budget: 3}
		if err := l.run(t, ""); err != nil {
			t.Fatal(err)
		}
		for _, at := range l.runs {
			ones := 0
			for _, run := range l.runs {
				if run.nodes == 1 && !run.start.After(at.start) && run.end.After(at.start) {
					ones++
				}
			}
			for _, run := range l.runs {
				if ones == 3 && run.nodes == 2 && run.step.Step != stepStorage && run.start.After(at.start) {
					t.Fatalf("three one-node cases ran together while %s waited", run.name)
				}
			}
		}
	})
}

func TestNothingWithAServerRunsBesideTheUpgrade(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		l := &landscape{budget: 30}
		if err := l.run(t, ""); err != nil {
			t.Fatal(err)
		}
		if l.runs[0].name != stepPreflight {
			t.Errorf("%s ended first, want the preflight", l.runs[0].name)
		}
		upgrade := l.find(t, stepUpgrade)
		for _, other := range l.runs {
			if other.name != stepUpgrade && other.nodes > 0 && other.step.Step != stepPreflight && other.start.Before(upgrade.end) {
				t.Errorf("%s started before the upgrade, which decides if the rest runs, had passed", other.name)
			}
		}
		if !l.find(t, stepNetworks).overlaps(upgrade) {
			t.Error("the networks waited for the upgrade, and they need no server")
		}
	})
}

func TestAFailurePastTheGateFailsTheRunAndStopsNothing(t *testing.T) {
	t.Parallel()
	const failing = pipelineTestPrefix + "RetryWhileCreating"
	broken := errors.New("the server never got ready")
	synctest.Test(t, func(t *testing.T) {
		l := &landscape{budget: 3, fails: map[string]error{failing: broken}}
		if err := l.run(t, ""); !errors.Is(err, broken) {
			t.Fatalf("run error = %v, want the failed case's", err)
		}
		failed, later := l.find(t, failing), 0
		for _, run := range l.runs {
			if run.step.Step != stepSweep && !run.start.Before(failed.end) {
				later++
			}
			if run.stopped != nil && run.step.Step != stepSweep {
				t.Errorf("%s was cancelled, so it couldn't delete its cluster: %v", run.name, run.stopped)
			}
		}
		if later == 0 {
			t.Error("no case started after the failure, so this proves nothing about them")
		}
		if sweep := l.runs[len(l.runs)-1]; sweep.step.Step != stepSweep {
			t.Errorf("ended with %s, want the sweep", sweep.name)
		}
		for _, row := range l.rows {
			want := proofPassed
			switch row.Step {
			case stepPipelineRecovery:
				want = proofFailed
			case stepEarlyDeletes: // the resumed run has them after what failed
				want = proofSkipped
			}
			if row.Status != want {
				t.Errorf("%s is recorded as %s, want %s", row.Step, row.Status, want)
			}
		}
		if err := verifyHardwareReceipt(releaseReceipt{CapacitySource: fixtureCapacitySource, Steps: l.rows}, fixtureHardwareSteps(), "", "", true); err == nil {
			t.Error("a run with a failed check got a proof")
		}
	})
}

// A case that needs every node runs late, when steps after its own have already
// passed.
func TestResumedRunRepeatsNoPassedCase(t *testing.T) {
	t.Parallel()
	const late = pipelineTestPrefix + "RetryAfterCreationSettles"
	synctest.Test(t, func(t *testing.T) {
		l := &landscape{budget: 3, nodes: map[string]int64{late: 3}, fails: map[string]error{late: errors.New("the server never got ready")}}
		if err := l.run(t, ""); err == nil {
			t.Fatal("the first run passed")
		}
		if l.status(stepStorage) != proofPassed || len(l.saved[fixtureStep(stepPipelineRecovery)]) == 0 {
			t.Fatalf("no later step passed, or no case was saved: %+v, %v", l.rows, l.saved)
		}
		var passed []string
		for _, run := range l.runs {
			if run.name != late {
				passed = append(passed, run.name)
			}
		}
		l.fails, l.runs = nil, nil
		if err := l.run(t, stepPipelineRecovery); err != nil {
			t.Fatal(err)
		}
		everyRun := []string{stepPreflight, stepUpgrade, stepSweep}
		for _, name := range requiredCaseNames() {
			ran := slices.ContainsFunc(l.runs, func(run landscapeRun) bool { return run.name == name })
			if want := !slices.Contains(passed, name) || slices.Contains(everyRun, name); ran != want {
				t.Errorf("%s ran again = %t, want %t", name, ran, want)
			}
		}
		if err := verifyHardwareReceipt(releaseReceipt{CapacitySource: fixtureCapacitySource, Steps: l.rows}, fixtureHardwareSteps(), "", "", false); err != nil {
			t.Errorf("the resumed run's receipt was refused: %v", err)
		}
	})
}

func TestACaseThatCannotFitIsRefused(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, status, rest string }{
		{testmatrix.PipelineNewClusterTest, proofFailed, proofPassed},
		{stepStorage, proofFailed, proofPassed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				l := &landscape{budget: 3, nodes: map[string]int64{tc.name: 4}}
				err := l.run(t, "")
				if waits := tc.name == stepStorage; waits != (err == nil) || !waits && !errors.Is(err, errHardwareCapacityInsufficient) {
					t.Fatalf("the run returned %v", err)
				}
				if slices.ContainsFunc(l.runs, func(run landscapeRun) bool { return run.name == tc.name }) {
					t.Errorf("%s started with 4 nodes on a budget of 3", tc.name)
				}
				step := tc.name
				if step == testmatrix.PipelineNewClusterTest {
					step = stepPipelineShared
				}
				if l.status(step) != tc.status || l.status(stepRest) != tc.rest {
					t.Errorf("recorded %+v, want %s %s and rest %s", l.rows, step, tc.status, tc.rest)
				}
			})
		})
	}
}

func TestCasesWithTheSameClusterNameTakeTurns(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		l := &landscape{budget: 30, names: map[string]string{stepStorage: "up", stepUpgradeWalkthroughs: "up"}}
		if err := l.run(t, ""); err != nil {
			t.Fatal(err)
		}
		if l.find(t, stepStorage).overlaps(l.find(t, stepUpgradeWalkthroughs)) {
			t.Error("two cases held the same cluster name at once")
		}
	})
	for _, tc := range []struct {
		a, b releaseStep
		same bool
	}{
		{releaseStep{"terraform/1.16.7", stepUpgradeWalkthroughs}, releaseStep{"terraform/1.17.3", stepUpgrade}, true},
		{releaseStep{"terraform/1.16.7", stepSmoke}, releaseStep{"tofu/1.13.11", stepSmoke}, true},
		{releaseStep{"terraform/1.16.7", stepUpgradeWalkthroughs}, releaseStep{"tofu/1.13.11", stepUpgrade}, false},
	} {
		if got := hardwareClusterName(tc.a) == hardwareClusterName(tc.b); got != tc.same {
			t.Errorf("%v and %v share a cluster name = %t, want %t", tc.a, tc.b, got, tc.same)
		}
	}
}

// The budget is what the project may hold. Someone else can still have the
// servers, and then a case waits instead of failing.
func TestACaseWaitsForServersTheLandscapeHasNotFreed(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		begin := time.Now()
		l := &landscape{budget: 3, free: func() int64 {
			if time.Since(begin) < 10*time.Minute {
				return 0
			}
			return 3
		}}
		var rows []releaseProofRow
		pool := hardwarePool{runner: l, report: io.Discard, journal: func(row releaseProofRow, _ error) error {
			rows = append(rows, row)
			return nil
		}}
		pool.run(t.Context(), []releaseStep{fixtureStep(stepPipelineShared), fixtureStep(stepPipelineCore)})
		if pool.stopped != nil || len(rows) != 2 {
			t.Fatalf("the pool returned %v with %+v", pool.stopped, rows)
		}
		second := l.find(t, hardwarePipelineGroups[stepPipelineCore][0])
		if waited := second.start.Sub(begin); waited < 10*time.Minute || waited > 11*time.Minute {
			t.Errorf("the second case started after %s, want it within a minute of the servers being free", waited)
		}
	})
}

func TestCasePeaksComeFromTheLiveClusterType(t *testing.T) {
	t.Parallel()
	settings := env{"ACC_REAL_WORKER_POOL": "workers"}
	for test, want := range map[string]int64{
		pipelineTestPrefix + "AdoptBeforeDestroy":             1,
		pipelineTestPrefix + "RecoverAfterRunnerLoss":         1,
		pipelineTestPrefix + "RetryWhileCreating":             1,
		testmatrix.PipelineReusedNameTest:                     1,
		testmatrix.PipelineDroppedDeleteTest:                  1,
		pipelineTestPrefix + "SkipDestroyWhenNoClusterExists": 0,
		testmatrix.PipelineSharedClusterTest:                  2,
		testmatrix.PipelineKilledScaleTest:                    2,
	} {
		if got, err := hardwareTestNodes(fixturePools(1), settings, test); err != nil || got != want {
			t.Errorf("%s holds %d nodes, %v, want %d", test, got, err, want)
		}
	}
	// The scale test asks for one control-plane node, whatever the default is.
	for test, want := range map[string]int64{pipelineTestPrefix + "AdoptBeforeDestroy": 3, testmatrix.PipelineKilledScaleTest: 2} {
		if got, err := hardwareTestNodes(fixturePools(3), settings, test); err != nil || got != want {
			t.Errorf("with three control-plane nodes %s holds %d, %v, want %d", test, got, err, want)
		}
	}
	settings["ACC_REAL_PIPELINE_NODE_POOL"] = `{"workers":{"node_count":1}}`
	if got, err := hardwareTestNodes(fixturePools(1), settings, pipelineTestPrefix+"AdoptBeforeDestroy"); err != nil || got != 2 {
		t.Errorf("a configured worker makes it %d nodes, %v, want 2", got, err)
	}
	if got, err := hardwareTestNodes(fixturePools(1), settings, testmatrix.PipelineSharedClusterTest); err != nil || got != 3 {
		t.Errorf("a shared cluster with a worker holds %d nodes, %v, want 3 with the refused create, which asks for none", got, err)
	}
}

// TestScalePeakDependsOnTheAPIVersion checks that an API that can't grow an
// empty pool requires one extra server because the test starts with one worker.
func TestScalePeakDependsOnTheAPIVersion(t *testing.T) {
	t.Setenv("REAL_API_KUBE_CONTEXT", "")
	d := hardwarePlatformDriver(t, 3, 0)
	for version, want := range map[string]int64{"v1.3.2": 2, "v1.3.1": 3} {
		t.Setenv("REAL_API_VERSION", version)
		cases, err := d.cases(t.Context(), fixtureStep(stepPipelineShared))
		if err != nil || len(cases) != 1 || cases[0].peak != want || cases[0].nodes != want-1 {
			t.Errorf("on %s the scale step has %+v, %v, want one case with %d nodes", version, cases, err, want)
		}
	}
	t.Setenv("REAL_API_VERSION", "")
	if cases, err := d.cases(t.Context(), fixtureStep(stepPipelineShared)); err == nil {
		t.Errorf("without an API version the scale step has %+v, want an error", cases)
	}
}

func TestEveryRequiredCaseHasAPeak(t *testing.T) {
	t.Setenv("REAL_API_KUBE_CONTEXT", "")
	t.Setenv("REAL_API_VERSION", "v1.3.2")
	d := hardwarePlatformDriver(t, 3, 0)
	d.do["LIVE_WORKERS"] = "1"
	peaks := map[string]int64{}
	for _, step := range fixtureHardwareSteps() {
		if step.Step == stepSweep {
			continue
		}
		cases, err := d.cases(t.Context(), step)
		if err != nil {
			t.Fatalf("%s: %v", step.Step, err)
		}
		for _, c := range cases {
			peaks[step.Step] = max(peaks[step.Step], c.most())
			if c.most() > 3 {
				t.Errorf("%s needs %d nodes and can't run on three", c.name, c.most())
			}
		}
	}
	for step, want := range fixtureWholeSteps {
		if step == stepUpgrade {
			want++ // the worker its cluster gets later
		}
		if peaks[step] != want {
			t.Errorf("%s holds %d nodes on a live type with an empty worker pool, want %d", step, peaks[step], want)
		}
	}
	if report := fmt.Sprint(peaks); !strings.Contains(report, stepPipelineShared+":2") {
		t.Errorf("peaks %s, want the shared cluster at two nodes, so it can run beside a one-node case", report)
	}
}

func TestAdmissionChecksEachMachineType(t *testing.T) {
	t.Parallel()
	pools := fixturePools(1)
	pools[0].MachineType = "/v1/regions/global/infrastructure/machine-types/cpu"
	pools[1].MachineType = "/v1/regions/global/infrastructure/machine-types/gpu"
	d := hardwareReleaseDriver{directory: t.TempDir(), do: env{"ACC_REAL_CLUSTER_TYPE": "test", "ACC_REAL_WORKER_POOL": "workers",
		"ACC_REAL_PIPELINE_NODE_POOL": `{"workers":{"node_count":1}}`}, catalog: map[string][]k0rdent.ClusterTypeNodePool{"test": pools}}
	cases, err := d.pipelineCases(t.Context(), releaseStep{}, []string{pipelineTestPrefix + "AdoptBeforeDestroy"})
	if err != nil {
		t.Fatal(err)
	}
	next := pooledCase{hardwareCase: cases[0]}
	p := hardwarePool{limit: 5, ledger: &usageLedger{}}
	c := hardwareCapacity{Budget: 5, Pools: []hardwarePoolCapacity{
		{MachineType: "cpu", Required: 1, Free: 4}, {MachineType: "gpu", Required: 1},
	}}
	if fits, short := p.fitsBeside(p.free(c), next); fits || !short {
		t.Error("spare CPUs admitted a cluster without its GPU")
	}
	c.Pools[1].Free = 1
	free := p.free(c)
	if fits, _ := p.fitsBeside(free, next); !fits {
		t.Fatal("a CPU and a GPU were available but the cluster didn't fit")
	}
	p.available.reserve(next.machines)
	if fits, _ := p.fitsBeside(free-next.nodes, next); fits {
		t.Error("a second cluster could take the same GPU")
	}
}
