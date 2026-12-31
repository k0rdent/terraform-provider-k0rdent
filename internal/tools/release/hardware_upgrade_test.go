package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

// upgradePassLog reports every case any upgrade step requires as passed.
func upgradePassLog() string {
	var log strings.Builder
	for _, stage := range slices.Sorted(maps.Keys(upgradeReleaseCases)) {
		for _, name := range upgradeReleaseCases[stage] {
			fmt.Fprintf(&log, "    --- PASS: %s (1.2s)\n", name)
		}
	}
	return log.String()
}

var (
	upgradeStep     = releaseStep{hardwareTerraform, stepUpgrade}
	coreStep        = fixtureStep(stepPipelineCore)
	sweepStep       = releaseStep{hardwareTerraform, stepSweep}
	errNewBuild     = errors.New("the destroy plan sent a write")
	errNeverCreated = fmt.Errorf("3 tries: %w: quota", errPreviousReleaseCreate)
)

// scriptedRun plays each step's results in order, the last one again after
// that, and nil for a step without any. It has one server, so steps take turns.
type scriptedRun struct {
	results  map[releaseStep][]error
	before   map[releaseStep]func()
	full     bool
	executed []releaseStep
	rows     []releaseProofRow
}

func (s *scriptedRun) action(step releaseStep) error {
	s.executed = append(s.executed, step)
	if before := s.before[step]; before != nil {
		before()
	}
	results := s.results[step]
	if len(results) == 0 {
		return nil
	}
	if len(results) > 1 {
		s.results[step] = results[1:]
	}
	return results[0]
}

func (s *scriptedRun) cases(_ context.Context, step releaseStep) ([]hardwareCase, error) {
	return []hardwareCase{{name: step.Step, nodes: 1, run: func(context.Context) (string, error) { return fixtureNote(step.Step), s.action(step) }}}, nil
}

func (s *scriptedRun) capacity(context.Context, bool) (hardwareCapacity, error) {
	if s.full {
		return hardwareCapacity{}, errHardwareCapacityInsufficient
	}
	return hardwareCapacity{Budget: 1, Pools: []hardwarePoolCapacity{{Required: 1, Free: 1}}}, nil
}

func (*scriptedRun) usage(context.Context) (projectUsage, error) { return nothingUsed(), nil }

func (*scriptedRun) passed(releaseStep, string) error { return nil }

func (s *scriptedRun) sweep(_ context.Context, step releaseStep) error { return s.action(step) }

func (s *scriptedRun) journal(row releaseProofRow, _ error) error {
	index := slices.IndexFunc(s.rows, func(old releaseProofRow) bool { return old.releaseStep == row.releaseStep })
	if index < 0 {
		s.rows = append(s.rows, row)
	} else {
		s.rows[index] = row
	}
	return nil
}

func (s *scriptedRun) row(step releaseStep) releaseProofRow {
	index := slices.IndexFunc(s.rows, func(row releaseProofRow) bool { return row.releaseStep == step })
	if index < 0 {
		return releaseProofRow{}
	}
	return s.rows[index]
}

func (s *scriptedRun) start(t *testing.T, from string, previous []releaseProofRow) error {
	t.Helper()
	return s.startWith(t.Context(), from, previous)
}

func (s *scriptedRun) startWith(ctx context.Context, from string, previous []releaseProofRow) error {
	run := hardwareRun{previous: previous, runner: s, journal: s.journal, report: io.Discard}
	return run.schedule(ctx, fixtureHardwareSteps(), from)
}

// runHardwareStep runs one step alone, as the first steps of a run do.
func runHardwareStep(ctx context.Context, runner hardwareRunner, step releaseStep) (releaseProofRow, error) {
	var row releaseProofRow
	var cause error
	pool := hardwarePool{runner: runner, report: io.Discard, journal: func(result releaseProofRow, err error) error {
		row, cause = result, err
		return nil
	}}
	pool.run(ctx, []releaseStep{step})
	return row, cause
}

// fixtureStep is a required step with the CLI version it runs on.
func fixtureStep(name string) releaseStep {
	steps := fixtureHardwareSteps()
	return steps[slices.IndexFunc(steps, func(step releaseStep) bool { return step.Step == name })]
}

func passedRows(steps []releaseStep) []releaseProofRow {
	var rows []releaseProofRow
	for _, step := range steps {
		rows = append(rows, releaseProofRow{releaseStep: step, Status: proofPassed, PoolGrowth: fixtureGrowth(step.Step), FakeDrift: fixtureGrowth(step.Step)})
	}
	return rows
}

func TestNothingRunsAfterAFailedUpgrade(t *testing.T) {
	t.Parallel()
	steps := fixtureHardwareSteps()
	for _, from := range []string{"", stepPipelineTokens} {
		t.Run("from "+from, func(t *testing.T) {
			t.Parallel()
			run := &scriptedRun{results: map[releaseStep][]error{upgradeStep: {errNewBuild}}}
			if err := run.start(t, from, passedRows(steps[:len(steps)-1])); !errors.Is(err, errNewBuild) {
				t.Fatalf("run error = %v, want the upgrade's", err)
			}
			if want := []releaseStep{steps[0], upgradeStep, sweepStep}; !slices.Equal(run.executed, want) {
				t.Fatalf("ran %v, want only the preflight, the upgrade and the sweep", run.executed)
			}
			if row := run.row(upgradeStep); row.Status != proofFailed {
				t.Errorf("the failed upgrade is recorded as %+v", row)
			}
		})
	}
}

func TestRunGoesOnWhenThePreviousReleaseNeverCreates(t *testing.T) {
	t.Parallel()
	steps := fixtureHardwareSteps()
	run := &scriptedRun{results: map[releaseStep][]error{upgradeStep: {errNeverCreated, nil}}}
	if err := run.start(t, "", nil); err != nil {
		t.Fatalf("a run that proved the upgrade at the end returned %v", err)
	}
	early := len(steps) - 2
	want := slices.Insert(slices.Clone(steps), early, upgradeStep)
	// This fixture gives the networks a server, so they wait for the gate too.
	want[2], want[3] = want[3], want[2]
	if !slices.Equal(run.executed, want) {
		t.Fatalf("ran %v, want the schedule and the upgrade again right before the early deletes", run.executed)
	}
	if run.executed[2] != coreStep {
		t.Fatalf("ran %v after the unproven upgrade, want the requested workflow", run.executed[2])
	}
	if row := run.row(upgradeStep); row.Status != proofPassed || row.Reason != provenLater {
		t.Errorf("the late pass is recorded as %+v", row)
	}
	slices.SortFunc(run.rows, func(a, b releaseProofRow) int {
		return slices.Index(steps, a.releaseStep) - slices.Index(steps, b.releaseStep)
	})
	if err := verifyHardwareReceipt(releaseReceipt{CapacitySource: fixtureCapacitySource, Steps: run.rows}, steps, "", "", false); err != nil {
		t.Errorf("the finished run's receipt was refused: %v", err)
	}
}

func TestFailedWorkflowStopsAnUnprovenRun(t *testing.T) {
	t.Parallel()
	run := &scriptedRun{results: map[releaseStep][]error{upgradeStep: {errNeverCreated, nil}, coreStep: {errNewBuild}}}
	err := run.start(t, "", nil)
	if !errors.Is(err, errNewBuild) || !errors.Is(err, errPreviousReleaseCreate) {
		t.Fatalf("run error = %v, want the workflow's failure and the unproven upgrade", err)
	}
	if want := []releaseStep{{hardwareTerraform, stepPreflight}, upgradeStep, coreStep, sweepStep}; !slices.Equal(run.executed, want) {
		t.Fatalf("ran %v, want nothing after the failed workflow but the sweep", run.executed)
	}
	if row := run.row(upgradeStep); row.Status != proofNotProven {
		t.Errorf("the upgrade is recorded as %+v, want not proven", row)
	}
}

func TestReleaseProofIsRefusedWhileTheUpgradeIsNotProven(t *testing.T) {
	t.Parallel()
	steps := fixtureHardwareSteps()
	run := &scriptedRun{results: map[releaseStep][]error{upgradeStep: {errNeverCreated}}}
	if err := run.start(t, "", nil); !errors.Is(err, errPreviousReleaseCreate) || !strings.Contains(err.Error(), "upgrade is not proven") {
		t.Fatalf("a run without a proven upgrade returned %v", err)
	}
	row := run.row(upgradeStep)
	if row.Status != proofNotProven || row.Reason != notProvenReason {
		t.Fatalf("the upgrade is recorded as %+v, want not proven", row)
	}
	for _, acceptWait := range []bool{false, true} {
		if err := verifyHardwareReceipt(releaseReceipt{CapacitySource: fixtureCapacitySource, Steps: run.rows}, steps, "", "", acceptWait); err == nil ||
			!strings.Contains(err.Error(), `upgrade has status "not proven"`) {
			t.Errorf("receipt with an unproven upgrade, accepting a hardware wait %t: %v", acceptWait, err)
		}
	}
}

func TestLaterUpgradeTryStopsAtThisBuildsFailure(t *testing.T) {
	t.Parallel()
	run := &scriptedRun{results: map[releaseStep][]error{
		upgradeStep: {errNeverCreated, errNewBuild},
	}}
	if err := run.start(t, "", nil); !errors.Is(err, errNewBuild) {
		t.Fatalf("run error = %v, want the later try's", err)
	}
	if row := run.row(upgradeStep); row.Status != proofFailed {
		t.Errorf("the later failure is recorded as %+v", row)
	}
	if last := run.executed[len(run.executed)-2:]; !slices.Equal(last, []releaseStep{upgradeStep, sweepStep}) {
		t.Errorf("ended with %v, want the upgrade's later try and the sweep", last)
	}
}

func TestResumedRunStartsWithTheUpgrade(t *testing.T) {
	t.Parallel()
	steps := fixtureHardwareSteps()
	storage := slices.Index(steps, fixtureStep(stepStorage))
	for _, tc := range []struct {
		name    string
		results map[releaseStep][]error
		scale   string
		want    []releaseStep
	}{
		{name: "proven before", scale: proofPassed,
			want: append([]releaseStep{steps[0], upgradeStep}, steps[storage:]...)},
		{name: "not proven in this run", scale: proofPassed, results: map[releaseStep][]error{upgradeStep: {errNeverCreated, nil}},
			want: append(append([]releaseStep{steps[0], upgradeStep}, steps[storage:len(steps)-2]...), upgradeStep, steps[len(steps)-2], sweepStep)},
		{name: "not proven before", scale: proofNotProven,
			want: append([]releaseStep{steps[0], upgradeStep}, steps[storage:]...)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			previous := passedRows(steps[:storage])
			for i := range previous {
				if previous[i].releaseStep == upgradeStep {
					previous[i].Status = tc.scale
				}
			}
			run := &scriptedRun{results: tc.results, rows: slices.Clone(previous)}
			if err := run.start(t, stepStorage, previous); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(run.executed, tc.want) {
				t.Fatalf("ran %v, want %v", run.executed, tc.want)
			}
			if err := verifyHardwareReceipt(releaseReceipt{CapacitySource: fixtureCapacitySource, Steps: run.rows}, steps, "", "", false); err != nil {
				t.Errorf("the resumed run's receipt was refused: %v", err)
			}
		})
	}
}

// previousReleaseMake answers each upgrade-test-real call with the next of
// logs. A log without a PASS line exits 2, as a failed make does.
func previousReleaseMake(t *testing.T, logs ...string) (*hardwareReleaseDriver, func() int) {
	t.Helper()
	driver := hardwarePlatformDriver(t, 3, 0)
	answers := t.TempDir()
	for i, log := range logs {
		if err := os.WriteFile(filepath.Join(answers, fmt.Sprint(i+1)), []byte(log), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	stub := "#!/bin/sh\necho call >> \"$CALLS\"\nlog=\"$ANSWERS/$(grep -c call \"$CALLS\")\"\ncat \"$log\"\ngrep -q -e '--- PASS' \"$log\" || exit 2\n"
	if err := os.WriteFile(filepath.Join(driver.directory, "make"), []byte(stub), 0o700); err != nil {
		t.Fatal(err)
	}
	driver.do["ANSWERS"] = answers
	driver.do["REAL_API_CONFIRM"] = "hardware.invalid"
	return driver, func() int {
		return strings.Count(string(readFile(t, driver.do["CALLS"])), "call\n")
	}
}

const (
	neverCreatedLog = "    provider_upgrade_setup_test.go:9: " + testmatrix.PreviousReleaseCreateFailed + "terraform apply: exit status 1: server %d never booted\n--- FAIL: TestAccPipeline_UpgradeFromPreviousRelease (9s)\n"
	leftoverLog     = "    provider_upgrade_setup_test.go:9: cluster up-terraform-walkthrough is still there after its destroy\n--- FAIL: TestAccPipeline_UpgradeFromPreviousRelease (9s)\n"
	newBuildLog     = "    provider_upgrade_setup_test.go:9: the plan after it isn't empty\n--- FAIL: TestAccPipeline_UpgradeFromPreviousRelease (9s)\n"
)

func TestOnlyThePreviousReleasesCreateIsTriedAgain(t *testing.T) {
	created := func(n int) string { return fmt.Sprintf(neverCreatedLog, n) }
	for _, tc := range []struct {
		name      string
		logs      []string
		calls     int
		status    string
		reported  []string
		unwritten string
	}{
		{name: "created on the third try", logs: []string{created(1), created(2), upgradePassLog()}, calls: 3, status: proofPassed,
			reported: []string{"try 1 of 3", "server 1 never booted", "try 2 of 3", "server 2 never booted"}, unwritten: "try 3 of 3"},
		{name: "never created", logs: []string{created(1), created(2), created(3), upgradePassLog()}, calls: 3, status: proofNotProven,
			reported: []string{"try 3 of 3", "server 3 never booted", "No tries are left."}},
		{name: "leftover still there", logs: []string{leftoverLog, upgradePassLog()}, calls: 1, status: proofFailed, unwritten: "try 1"},
		{name: "this build failed", logs: []string{newBuildLog, upgradePassLog()}, calls: 1, status: proofFailed, unwritten: "try 1"},
		{name: "this build failed on the second try", logs: []string{created(1), newBuildLog, upgradePassLog()}, calls: 2, status: proofFailed,
			reported: []string{"try 1 of 3"}, unwritten: "try 2 of 3"},
	} {
		for _, step := range []releaseStep{upgradeStep, upgradeStep} {
			t.Run(tc.name+"/"+step.Step, func(t *testing.T) {
				driver, calls := previousReleaseMake(t, tc.logs...)
				report := new(bytes.Buffer)
				driver.report = report
				row, err := runHardwareStep(t.Context(), driver, step)
				if row.Status != tc.status || (err == nil) != (tc.status == proofPassed) {
					t.Fatalf("row %+v, error %v, want status %q", row, err, tc.status)
				}
				if got := calls(); got != tc.calls {
					t.Errorf("ran the upgrade %d times, want %d", got, tc.calls)
				}
				journal := new(strings.Builder)
				if raw, readErr := os.ReadFile(filepath.Join(driver.directory, "hardware-results.jsonl")); readErr == nil {
					journal.Write(raw)
				}
				for _, want := range tc.reported {
					if !strings.Contains(report.String(), want) || !strings.Contains(journal.String(), want) {
						t.Errorf("report or journal doesn't name %q:\n%s\n%s", want, report, journal)
					}
				}
				if tc.unwritten != "" && strings.Contains(report.String(), tc.unwritten) {
					t.Errorf("report names %q:\n%s", tc.unwritten, report)
				}
			})
		}
	}
}

// A cluster that's confirmed deleted can still hold its servers, and the platform
// accepts a create without one and fails it.
func TestTheNextTryWaitsForTheDeletedClustersServers(t *testing.T) {
	driver, calls := previousReleaseMake(t, fmt.Sprintf(neverCreatedLog, 1), upgradePassLog())
	free := reservedMachine("a", "org-a", "Ready", "")
	machines := func(second string) string { return machineList(free, reservedMachine("b", "org-a", "Ready", second)) }
	e := reservationEnv(t, machines(`,"instanceTypeId":"old-type"`))
	kubectl := filepath.Join(filepath.SplitList(e["PATH"])[0], "kubectl")
	for _, name := range []string{"REAL_API_KUBE_CONTEXT", "REAL_API_CAPACITY_SOURCE", "REAL_API_CAPACITY_POOLS", "REAL_API_ORGANIZATION_ID", "K0RDENT_REGION", hardwareNodeBudget} {
		driver.do[name] = e[name]
	}
	driver.do["PATH"] = driver.directory + string(os.PathListSeparator) + e["PATH"]
	t.Setenv("PATH", driver.do["PATH"])
	readings := filepath.Join(t.TempDir(), "readings")
	// Both servers are free before the first try. After it, one is wiped for two
	// readings.
	wiping := "#!/bin/sh\nif [ -s \"$CALLS\" ]; then echo reading >>'" + readings + "'; fi\n" +
		"if [ -s '" + readings + "' ] && [ \"$(grep -c reading '" + readings + "')\" -lt 3 ]; then\ncat <<'JSON'\n" +
		machines(`,"instanceTypeId":"old-type"`) + "\nJSON\nelse\ncat <<'JSON'\n" + machines("") + "\nJSON\nfi\n"
	if err := os.WriteFile(kubectl, []byte(wiping), 0o700); err != nil {
		t.Fatal(err)
	}
	driver.serverPause = 10 * time.Millisecond
	started := 0
	stub := string(readFile(t, filepath.Join(driver.directory, "make")))
	stub = strings.Replace(stub, "echo call", "cp '"+readings+"' '"+readings+".at-call' 2>/dev/null\necho call", 1)
	if err := os.WriteFile(filepath.Join(driver.directory, "make"), []byte(stub), 0o700); err != nil {
		t.Fatal(err)
	}
	row, err := runHardwareStep(t.Context(), driver, upgradeStep)
	if raw, readErr := os.ReadFile(readings + ".at-call"); readErr == nil {
		started = strings.Count(string(raw), "reading")
	}
	if err != nil || row.Status != proofPassed || calls() != 2 || started != 3 {
		t.Fatalf("row %+v, %v after %d tries, the second one started after %d readings, want 2 tries and 3 readings", row, err, calls(), started)
	}
}

func TestPreviousReleaseIsNotTriedAgainElsewhere(t *testing.T) {
	never := fmt.Sprintf(neverCreatedLog, 1)
	t.Run("other walkthroughs", func(t *testing.T) {
		driver, calls := previousReleaseMake(t, never, upgradePassLog())
		_, err := runHardwareStep(t.Context(), driver, releaseStep{hardwareTerraform, stepUpgradeWalkthroughs})
		if err == nil || errors.Is(err, errPreviousReleaseCreate) || calls() != 1 {
			t.Fatalf("the other directories returned %v after %d runs, want one plain failure", err, calls())
		}
	})
	t.Run("kind", func(t *testing.T) {
		driver, calls := previousReleaseMake(t, never, upgradePassLog())
		if _, err := runKindReleaseStep(t.Context(), driver, "localhost", upgradeStep); err == nil || calls() != 1 {
			t.Fatalf("kind returned %v after %d runs, want one failure", err, calls())
		}
	})
	t.Run("cancelled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		cause := errors.New("interrupted")
		if err := previousReleaseFailure(ctx, upgradeStep, strings.NewReader(never), cause); !errors.Is(err, cause) {
			t.Fatalf("a cancelled step returned %v, want its own error", err)
		}
	})
}

func TestUnprovenUpgradeLeavesProgressWithoutProof(t *testing.T) {
	t.Setenv("REAL_API_KUBE_CONTEXT", "")
	driver, _ := previousReleaseMake(t, fmt.Sprintf(neverCreatedLog, 1), fmt.Sprintf(neverCreatedLog, 2), fmt.Sprintf(neverCreatedLog, 3))
	driver.steps = []releaseStep{upgradeStep, sweepStep}
	row, cause := runHardwareStep(t.Context(), driver, upgradeStep)
	if err := driver.record(row, cause); err != nil {
		t.Fatal(err)
	}
	var saved hardwareProgress
	if err := json.Unmarshal(readFile(t, filepath.Join(driver.directory, hardwareProgressFile)), &saved); err != nil {
		t.Fatal(err)
	}
	if len(saved.Receipt.Steps) != 1 || saved.Receipt.Steps[0].Status != proofNotProven || saved.Receipt.Steps[0].Reason != notProvenReason {
		t.Fatalf("saved %+v, want the upgrade not proven with a reason that quotes no error", saved.Receipt.Steps)
	}
	if decision := driver.tierDecision(row); !strings.Contains(decision, "Tier 1 is incomplete") {
		t.Errorf("tier decision = %q", decision)
	}
	if err := driver.record(releaseProofRow{releaseStep: upgradeStep, Status: proofPassed, Reason: provenLater}, nil); err != nil {
		t.Fatal(err)
	}
	journal := string(readFile(t, filepath.Join(driver.directory, "hardware-results.jsonl")))
	if !strings.Contains(journal, `"failure_source":"previous release"`) || !strings.Contains(journal, "The required pipeline and state upgrade passed") {
		t.Errorf("the journal lacks the previous release's failure or the settled tier:\n%s", journal)
	}
}

// Every separate case that hardware leaves out names tests that run there. Both
// sets run these, so each CLI version still has every assertion.
func TestMergedTestsReplaceSeparateHardwareCases(t *testing.T) {
	t.Parallel()
	hardware := mergedHardwareChecks()
	for separate, homes := range testmatrix.MergedCases {
		if len(homes) == 0 {
			t.Errorf("nothing holds the assertions of %s", separate)
		}
		for _, name := range hardware {
			if name == separate || strings.HasPrefix(name, separate+"/") || strings.HasPrefix(separate, name+"/") {
				t.Errorf("hardware still runs %s for %s", name, separate)
			}
		}
		for _, home := range homes {
			if !slices.Contains(hardware, home) {
				t.Errorf("%s stands for %s, and hardware doesn't require it", home, separate)
			}
		}
	}
}

func mergedHardwareChecks() []string {
	hardware := hardwarePipelineCases()
	for _, stage := range hardwareReleaseSteps([]string{hardwareTerraform}) {
		if stage.Step == stepRest {
			hardware = append(hardware, testmatrix.HardwarePoolGrowth)
		}
		hardware = append(hardware, upgradeReleaseCases[stage.Step]...)
	}
	return hardware
}

// hardwarePipelineCases lists the pipeline tests of the required set, with the
// merged tests' checks by name.
func hardwarePipelineCases() []string {
	var cases []string
	for _, group := range hardwareStages {
		for _, name := range hardwarePipelineGroups[group] {
			cases = append(cases, requiredPipelineChecks(name, nil)...)
		}
	}
	return cases
}

func TestSharedStepSelectsOneTestAndRequiresEveryCheck(t *testing.T) {
	t.Setenv("REAL_API_KUBE_CONTEXT", "")
	t.Setenv("REAL_API_VERSION", "v1.4.0")
	labels := []string{"terraform_1.16.7", "tofu_1.13.11"}
	for step, test := range map[string]string{stepPipelineShared: testmatrix.PipelineNewClusterTest, stepEarlyDeletes: testmatrix.PipelineEarlyDeleteTest} {
		checks := append([]string{test}, checksOnEveryCLI(test, labels)...)
		for _, missing := range append([]string{""}, checks...) {
			checkSharedLog(t, step, checks, missing)
		}
	}
}

func checkSharedLog(t *testing.T, step string, checks []string, missing string) {
	t.Helper()
	driver := hardwarePlatformDriver(t, 3, 0)
	driver.clis, driver.cliDir = []string{hardwareTerraform, "terraform/1.16.7", "tofu/1.13.11"}, "/clis"
	stub := "#!/bin/sh\nprintf '%s\\n' \"$@\" >> \"$CALLS\"\ncat <<'RESULTS'\n"
	for _, name := range checks {
		if name != missing {
			stub += "    --- PASS: " + name + " (0.1s)\n"
		}
	}
	if err := os.WriteFile(filepath.Join(driver.directory, "make"), []byte(stub+"RESULTS\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	_, err := runHardwareStep(t.Context(), driver, releaseStep{hardwareTerraform, step})
	if missing == "" && err != nil || missing != "" && (err == nil || !strings.Contains(err.Error(), missing)) {
		t.Errorf("without %q %s returned %v", missing, step, err)
	}
	calls := string(readFile(t, driver.do["CALLS"]))
	if strings.Count(calls, "RUN=") != 1 || !strings.Contains(calls, "RUN=^"+checks[0]+"\\z\n") {
		t.Errorf("%s selected %s", step, calls)
	}
}

func TestKindRunsTheSeparateCasesAndTheSharedChecks(t *testing.T) {
	t.Chdir("../../..")
	cases, err := releasePipelineCases()
	if err != nil {
		t.Fatal(err)
	}
	want := append(slices.Collect(maps.Keys(testmatrix.MergedCases)), testmatrix.SharedClusterChecks()...)
	want = slices.DeleteFunc(want, func(name string) bool { return name == testmatrix.PipelineUpgradeScaleTest })
	for _, name := range testmatrix.ReusedNameChecks() {
		if !slices.Contains(cases, name) {
			t.Errorf("kind doesn't require %s", name)
		}
	}
	want = append(want, testmatrix.PipelineReusedNameTest, testmatrix.PipelineKilledScaleTest)
	for _, name := range want {
		if test, _, _ := strings.Cut(name, "/"); !slices.Contains(cases, name) && !slices.Contains(cases, test) {
			t.Errorf("kind doesn't require %s", name)
		}
	}
	for _, name := range []string{testmatrix.PipelineUpgradeTest, testmatrix.PipelineUpgradeScaleTest,
		testmatrix.PipelineNewClusterTest, testmatrix.PipelineEarlyDeleteTest, testmatrix.PipelineOldClusterTest} {
		if slices.Contains(cases, name) {
			t.Errorf("the kind pipeline requires %s, whose checks it runs elsewhere", name)
		}
	}
}

func TestHardwareUpgradeStepsAskOnlyForTheirNodes(t *testing.T) {
	for _, tc := range []struct {
		step    string
		minimum int
		want    int64
	}{
		{stepUpgrade, 0, 1}, {stepUpgrade, 1, 2},
		{stepUpgradeWalkthroughs, 0, 3}, {stepUpgradeWalkthroughs, 1, 4},
	} {
		d := hardwarePlatformDriver(t, 4, tc.minimum)
		if got, err := hardwareStepNodes(t.Context(), d.do, tc.step); err != nil || got != tc.want {
			t.Errorf("%s with a worker minimum of %d needs %d nodes, %v, want %d", tc.step, tc.minimum, got, err, tc.want)
		}
	}
}

func TestReusedNameRequiresEveryCheck(t *testing.T) {
	t.Setenv("REAL_API_KUBE_CONTEXT", "")
	t.Setenv("REAL_API_VERSION", "v1.4.0")
	const parent = testmatrix.PipelineReusedNameTest
	save, leave, apply := parent+"/save-a-destroy", parent+"/leave-the-replacement-alone", parent+"/apply-the-saved-destroy"
	for separate, want := range map[string][]string{
		"LeaveAReusedNameAlone":         {leave},
		"SavedDestroyLeavesAReusedName": {save, apply},
	} {
		if got := testmatrix.MergedCases[pipelineTestPrefix+separate]; !slices.Equal(got, want) {
			t.Errorf("%s is covered by %v, want %v", separate, got, want)
		}
	}
	for _, missing := range []string{"", save, leave, apply} {
		driver := hardwarePlatformDriver(t, 3, 0)
		stub := "#!/bin/sh\nprintf '%s\\n' \"$@\" >> \"$CALLS\"\ncat <<'RESULTS'\n"
		for _, name := range []string{parent, save, leave, apply, pipelineTestPrefix + "SkipDestroyWhenNoClusterExists", pipelineTestPrefix + "DeleteWithARefusedVersion"} {
			if name == missing {
				name += "-renamed"
			}
			stub += "--- PASS: " + name + " (0.1s)\n"
		}
		if err := os.WriteFile(filepath.Join(driver.directory, "make"), []byte(stub+"RESULTS\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		_, err := runHardwareStep(t.Context(), driver, fixtureStep(stepPipelineTokens))
		if missing == "" && err != nil || missing != "" && (err == nil || !strings.Contains(err.Error(), missing)) {
			t.Errorf("without %q the tokens step returned %v", missing, err)
		}
		if calls := string(readFile(t, driver.do["CALLS"])); strings.Count(calls, "RUN=^"+parent+"\\z\n") != 1 {
			t.Errorf("expected one selection of %s in %s", parent, calls)
		}
	}
}

func TestMergedCasesRequireTheOtherHardwareChecks(t *testing.T) {
	t.Parallel()
	for separate, checks := range map[string][]string{
		testmatrix.PipelineKilledUpdateTest:                 {testmatrix.PipelineNewClusterTest + "/kill-the-scale-from-zero", testmatrix.HardwarePoolGrowth},
		pipelineTestPrefix + "TagChangesKeepTheCreateToken": {testmatrix.PipelineReusedNameTest},
		pipelineTestPrefix + "TokenToAnOlderCluster":        {testmatrix.PipelineNewClusterTest + "/" + testmatrix.SharedRecovery},
		testmatrix.PipelineDroppedDeleteTest:                {testmatrix.PipelineNewClusterTest + "/destroy-after-two-lost-answers"},
	} {
		for _, name := range checks {
			if !slices.Contains(testmatrix.MergedCases[separate], name) {
				t.Errorf("%s must also require %s", separate, name)
			}
		}
	}
}

func TestRequiredUpgradeChecksCannotDisappear(t *testing.T) {
	t.Parallel()
	var driver hardwareReleaseDriver
	for _, stage := range []string{stepUpgrade, stepNetworks, stepUpgradeWalkthroughs} {
		for _, name := range upgradeReleaseCases[stage] {
			for _, replacement := range []string{"", "--- SKIP: " + name, "--- FAIL: " + name} {
				log := strings.ReplaceAll(upgradePassLog(), "--- PASS: "+name+" (1.2s)", replacement)
				if err := driver.verifyReleaseTestLog(stage, strings.NewReader(log), nil); err == nil {
					t.Errorf("%s accepted %q in place of a pass for %s", stage, replacement, name)
				}
			}
		}
	}
}

// TestRequestedChecksAreRequiredByName checks that each of the five required
// checks passes on its own. Neither a skip nor an override counts as a pass.
func TestRequestedChecksAreRequiredByName(t *testing.T) {
	t.Setenv("REAL_API_KUBE_CONTEXT", "")
	t.Setenv("REAL_API_VERSION", "v1.4.0")
	holder := map[string]releaseStep{}
	for _, step := range fixtureHardwareSteps() {
		for _, test := range hardwarePipelineGroups[step.Step] {
			holder[test] = step
		}
	}
	if len(testmatrix.RequestedTests()) != 5 {
		t.Fatalf("want five requested checks, have %v", testmatrix.RequestedTests())
	}
	for _, requested := range testmatrix.RequestedTests() {
		step, ok := holder[requested]
		if !ok || step.CLI != hardwareTerraform {
			t.Errorf("%s runs in %+v, want a required step on %s", requested, step, hardwareTerraform)
			continue
		}
		if len(testmatrix.MergedCases[requested]) != 0 {
			t.Errorf("%s has stand-ins: %v", requested, testmatrix.MergedCases[requested])
		}
		for _, outcome := range []string{"PASS", "SKIP", "FAIL", ""} {
			driver := hardwarePlatformDriver(t, 3, 0)
			stub := "#!/bin/sh\ncat <<'RESULTS'\n"
			for _, test := range hardwarePipelineGroups[step.Step] {
				for _, name := range requiredPipelineChecks(test, nil) {
					switch {
					case name != requested:
						stub += "--- PASS: " + name + " (0.1s)\n"
					case outcome != "":
						stub += "--- " + outcome + ": " + name + " (0.1s)\n"
					}
				}
			}
			if err := os.WriteFile(filepath.Join(driver.directory, "make"), []byte(stub+"RESULTS\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			row, err := runHardwareStep(t.Context(), driver, step)
			if passed := outcome == "PASS"; passed != (err == nil) || passed != (row.Status == proofPassed) || !passed && !strings.Contains(err.Error(), requested) {
				t.Errorf("%s with the outcome %q is recorded as %s: %v", requested, outcome, row.Status, err)
			}
		}
		approval := hardwareOverride{Release: "v0.2.0", Steps: []hardwareOverrideStep{{releaseStep: step, Reason: "Lab outage."}}}
		if _, err := approval.requiredSteps("v0.2.0", "../../..", []releaseStep{step}); err == nil || !strings.Contains(err.Error(), "requested check") {
			t.Errorf("an override of %s returned %v", step.Step, err)
		}
	}
}

// The scale from zero runs on a cluster without a create token, and nothing
// else shows that. An API that can't grow an empty pool leaves it unproven.
func TestTheTokenlessScaleIsRequiredInFull(t *testing.T) {
	t.Parallel()
	const test = testmatrix.PipelineScaleFromZeroTest
	if !slices.ContainsFunc(fixtureHardwareSteps(), func(step releaseStep) bool {
		return step.CLI == hardwareTerraform && slices.Contains(hardwarePipelineGroups[step.Step], test)
	}) {
		t.Fatalf("no required step runs %s", test)
	}
	if len(testmatrix.MergedCases[test]) != 0 {
		t.Errorf("%s has stand-ins", test)
	}
	pass := "--- PASS: " + test + " (1.0s)\n"
	for log, want := range map[string]string{
		pass:                                     "",
		strings.Replace(pass, "PASS", "SKIP", 1): "was skipped",
		"ok\n":                                   "did not report a passing result",
		"    x_test.go:1: " + testmatrix.EmptyPoolGuardOnly + "workers warned and refused before any cluster write\n" + pass: "growth wasn't checked",
		"    x_test.go:1: landscape gap no-hosts: the scale back to zero is left out\n" + pass:                               "left out",
	} {
		err := new(hardwareReleaseDriver).verifyReleaseTestLog(stepPipeline, strings.NewReader(log), requiredPipelineChecks(test, nil))
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("%q returned %v, want %q", log, err, want)
		}
	}
}
