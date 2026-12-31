package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

// setsFixture is a proof directory and a make that passes every release case,
// except the one named by FAIL_RUN and FAIL_CLI.
type setsFixture struct {
	t      *testing.T
	base   *hardwareReleaseDriver
	report *bytes.Buffer
}

func newSetsFixture(t *testing.T) setsFixture {
	t.Helper()
	t.Setenv("REAL_API_KUBE_CONTEXT", "")
	t.Setenv("REAL_API_VERSION", "v1.4.0-dev.10")
	d := hardwarePlatformDriverWithCatalogs(t, hardwareQuotaHTTP(t, "3"), 0, `{"shareTypes":[{"state":"active"}],"totalCount":1}`)
	var stub strings.Builder
	stub.WriteString("#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$CALLS\"\n" +
		"if [ -n \"$FAIL_RUN\" ]; then case \"$*\" in *\"$FAIL_CLI\"*) case \"$*\" in *\"$FAIL_RUN\"*) exit 2;; esac;; esac; fi\n" +
		"cat <<'RESULTS'\n" + restPassLog + upgradePassLog())
	passing := append(hardwarePipelineCases(), "TestAccCluster_AbsoluteClusterTypeCreates/cluster")
	for _, test := range extraPipelineTests {
		passing = append(passing, requiredPipelineChecks(test, nil)...)
	}
	for _, name := range passing {
		fmt.Fprintf(&stub, "--- PASS: %s (0.1s)\n", name)
	}
	stub.WriteString("RESULTS\n")
	if err := os.WriteFile(filepath.Join(d.directory, "make"), []byte(stub.String()), 0o700); err != nil {
		t.Fatal(err)
	}
	return setsFixture{t: t, base: d, report: new(bytes.Buffer)}
}

// start is one call of make test-hardware-release with a driver of its own.
func (f setsFixture) start(extra bool) error {
	f.t.Helper()
	clis, err := parseReleaseCLIs(proofWorkflowFixture)
	if err != nil {
		f.t.Fatal(err)
	}
	f.report.Reset()
	d := *f.base
	d.report = &lockedWriter{w: f.report}
	d.steps, d.extra = hardwareReleaseSteps(clis), hardwareExtraSteps(clis)
	d.progress = hardwareProgress{Scope: "fixture", Cases: map[string][]string{}, Receipt: releaseReceipt{
		Version: sourceReceiptVersion, Environment: proofHardware, CapacitySource: fixtureCapacitySource, Tree: proofCommitFixture, GoVersion: "go1.27.5",
		APIVersion: f.base.progress.Receipt.APIVersion}}
	if d.do[extraFailureNotes] != "" {
		return d.noteExtraFailures()
	}
	return d.runSets(f.t.Context(), extra)
}

func (f setsFixture) fail(step releaseStep) {
	engine, version, _ := strings.Cut(step.CLI, "/")
	f.base.do["FAIL_CLI"], f.base.do["FAIL_RUN"] = engine+"_"+version+"/", step.Step
	if step.Step == stepSmoke {
		f.base.do["FAIL_RUN"] = releaseSmokeFilter
	}
}

func (f setsFixture) receipt() releaseReceipt {
	f.t.Helper()
	receipt, err := decodeReleaseReceipt(readFile(f.t, filepath.Join(f.base.directory, hardwareProofFile)))
	if err != nil {
		f.t.Fatal(err)
	}
	return receipt
}

// calls returns the tests make was asked for since the last call, by CLI.
func (f setsFixture) calls() []releaseStep {
	f.t.Helper()
	raw, err := os.ReadFile(f.base.do["CALLS"])
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		f.t.Fatal(err)
	}
	if err := os.Remove(f.base.do["CALLS"]); err != nil {
		f.t.Fatal(err)
	}
	var steps []releaseStep
	for line := range strings.SplitSeq(strings.TrimSpace(string(raw)), "\n") {
		step := releaseStep{}
		for i, arg := range strings.Fields(line) {
			name, value, _ := strings.Cut(arg, "=")
			switch {
			case i == 1:
				step.Step = arg
			case name == "TF_BIN":
				engine, version, _ := strings.Cut(filepath.Base(filepath.Dir(value)), "_")
				step.CLI = engine + "/" + version
			case arg == releaseSmokeFilter:
				step.Step = stepSmoke
			case name == "RUN":
				step.Step = strings.ReplaceAll(strings.TrimSuffix(strings.TrimPrefix(value, "^"), `\z`), `\z/^`, "/")
			}
		}
		steps = append(steps, step)
	}
	return steps
}

func sortedSteps(steps []releaseStep) []string {
	var names []string
	for _, step := range steps {
		names = append(names, step.Step+" on "+step.CLI)
	}
	slices.Sort(names)
	return names
}

func fixtureExtraSteps(t *testing.T) []releaseStep {
	t.Helper()
	clis, err := parseReleaseCLIs(proofWorkflowFixture)
	if err != nil {
		t.Fatal(err)
	}
	return hardwareExtraSteps(clis)
}

func TestDefaultRunStartsNoExtraTest(t *testing.T) {
	f := newSetsFixture(t)
	if err := f.start(false); err != nil {
		t.Fatal(err)
	}
	extra := fixtureExtraSteps(t)
	for _, call := range f.calls() {
		if slices.Contains(extra, call) {
			t.Errorf("the required set ran the extra test %s on %s", call.Step, call.CLI)
		}
	}
	if receipt := f.receipt(); len(receipt.Extra) != 0 {
		t.Errorf("the receipt lists extra results %+v", receipt.Extra)
	}
	if got := strings.Count(f.report.String(), "  not run  "); got != len(extra) {
		t.Errorf("the report lists %d extra tests as not run, want %d:\n%s", got, len(extra), f.report)
	}
}

func TestOptionRunsEveryExtraTestAfterTheRequiredSet(t *testing.T) {
	f := newSetsFixture(t)
	if err := f.start(true); err != nil {
		t.Fatal(err)
	}
	calls := f.calls()
	required := slices.IndexFunc(calls, func(step releaseStep) bool { return step.Step == stepSweep }) + 1
	extra := fixtureExtraSteps(t)
	if slices.ContainsFunc(calls[:required], func(step releaseStep) bool { return slices.Contains(extra, step) }) {
		t.Errorf("an extra test ran before the required set ended with its sweep: %v", calls[:required])
	}
	ran := calls[required : len(calls)-1]
	if got, want := sortedSteps(ran), sortedSteps(extra); !slices.Equal(got, want) {
		t.Errorf("ran %v, want each extra test once: %v", got, want)
	}
	if last := calls[len(calls)-1]; last.Step != stepSweep {
		t.Errorf("the extra set ended with %v, want a sweep of its own", last)
	}
	receipt := f.receipt()
	if len(receipt.Extra) != len(extra) || strings.Count(f.report.String(), "  passed   ") != len(extra) {
		t.Errorf("%d results in the receipt, want %d, with the report:\n%s", len(receipt.Extra), len(extra), f.report)
	}
}

func TestExtraTestsRunAloneAfterAFinishedProofAndResume(t *testing.T) {
	f := newSetsFixture(t)
	if err := f.start(false); err != nil {
		t.Fatal(err)
	}
	f.calls()
	proof := f.receipt()
	extra := fixtureExtraSteps(t)
	// This is one of the first tests to start. It's also the last to start
	// when only tests of its size are left, since it has failed. Only the early
	// deletes come after it.
	broken := releaseStep{"terraform/1.16.7", pipelineTestPrefix + "AdoptBeforeDestroy"}
	f.fail(broken)
	if err := f.start(true); err == nil || !strings.Contains(err.Error(), stageName(broken)) {
		t.Fatalf("the failed extra test was lost: %v", err)
	}
	first := f.calls()
	if slices.ContainsFunc(first, func(step releaseStep) bool { return step.Step != stepSweep && !slices.Contains(extra, step) }) {
		t.Errorf("the finished required set ran again: %v", first)
	}
	stopped := f.receipt()
	if stopped.Record != proof.Record || !slices.Equal(stopped.Steps, proof.Steps) {
		t.Errorf("the extra set changed the required proof: %+v, want %+v", stopped, proof)
	}
	if len(stopped.Extra) == len(extra) {
		t.Fatal("every extra test ran after the failure, so there is nothing to resume")
	}
	if !strings.Contains(f.report.String(), "  failed   "+stageName(broken)+". It failed and blocks publishing") {
		t.Errorf("the report doesn't show the failure:\n%s", f.report)
	}

	f.base.do["FAIL_RUN"] = ""
	if err := f.start(true); err != nil {
		t.Fatal(err)
	}
	second := f.calls()
	for _, step := range extra {
		passed := slices.ContainsFunc(stopped.Extra, func(row extraProofRow) bool { return row.releaseStep == step && row.Status == proofPassed })
		if slices.Contains(second, step) == passed {
			t.Errorf("%s: passed before = %t, ran again = %t", stageName(step), passed, slices.Contains(second, step))
		}
	}
	second = slices.DeleteFunc(second, deletesWhileCreating)
	if last := second[len(second)-2]; last != broken {
		t.Errorf("the failed test ran before %v, so failing again would have held it up", last)
	}
}

// TestResumedDriverRepeatsNoSavedCase checks that a resumed run uses the
// progress file to skip completed cases, including those in the failed step.
func TestResumedDriverRepeatsNoSavedCase(t *testing.T) {
	f := newSetsFixture(t)
	steps := hardwareReleaseSteps([]string{hardwareTerraform, "terraform/1.16.7", "terraform/1.17.2", "tofu/1.12.13", "tofu/1.13.11"})
	recovery := steps[slices.IndexFunc(steps, func(step releaseStep) bool { return step.Step == stepPipelineRecovery })]
	broken := releaseStep{recovery.CLI, pipelineTestPrefix + "RetryAfterCreationSettles"}
	f.fail(broken)
	if err := f.start(false); err == nil {
		t.Fatal("the run passed without its interrupted create")
	}
	first := f.calls()
	f.base.do["FAIL_RUN"], f.base.do["FROM"] = "", stepPipelineRecovery
	if err := f.start(false); err != nil {
		t.Fatal(err)
	}
	second := f.calls()
	if !slices.Contains(second, broken) {
		t.Errorf("the resumed run left out the failed case: %v", second)
	}
	saved := 0
	for _, step := range first {
		if step == broken || !strings.HasPrefix(step.Step, pipelineTestPrefix) {
			continue
		}
		saved++
		if slices.Contains(second, step) {
			t.Errorf("%s passed before and ran again", stageName(step))
		}
	}
	if saved < len(hardwarePipelineGroups[stepPipelineRecovery]) {
		t.Errorf("only %d cases passed before the failure, so this proves little: %v", saved, first)
	}
}

func TestExtraTestsWaitForAPassedRequiredSet(t *testing.T) {
	f := newSetsFixture(t)
	f.fail(releaseStep{hardwareTerraform, pipelineTestPrefix + "RetryWhileCreating"})
	if err := f.start(true); err == nil {
		t.Fatal("the required set passed without its retry")
	}
	extra := fixtureExtraSteps(t)
	if calls := f.calls(); slices.ContainsFunc(calls, func(step releaseStep) bool { return slices.Contains(extra, step) }) {
		t.Errorf("an extra test ran after the required set failed: %v", calls)
	}

	// A step that waits for hardware leaves a receipt, but it hasn't passed.
	waiting := newSetsFixture(t)
	waiting.base.do["REAL_API_CLUSTER_TYPE"] = platformClusterType
	waiting.base.do["TF_VAR_cluster_type_id"] = platformClusterType
	waiting.base.do["LIVE_WORKERS"] = "3"
	if err := waiting.start(true); err == nil || !strings.Contains(err.Error(), "start only after the required set passed") {
		t.Fatalf("extra tests beside a waiting storage step returned %v", err)
	}
	if calls := waiting.calls(); slices.ContainsFunc(calls, func(step releaseStep) bool { return slices.Contains(extra, step) }) {
		t.Errorf("an extra test ran while the required set waits for hardware: %v", calls)
	}
}

// TestARunThatWaitsForHardwareFailsWithoutADecision checks that a step still
// waiting for hardware leaves the run incomplete until a release decision is
// recorded.
func TestARunThatWaitsForHardwareFailsWithoutADecision(t *testing.T) {
	for _, accept := range []string{"", "0", "1"} {
		t.Run("accept "+accept, func(t *testing.T) {
			f := newSetsFixture(t)
			f.base.do["REAL_API_CLUSTER_TYPE"] = platformClusterType
			f.base.do["TF_VAR_cluster_type_id"] = platformClusterType
			f.base.do["LIVE_WORKERS"] = "3"
			f.base.do[acceptWaitingHardware] = accept
			err := f.start(false)
			if !slices.ContainsFunc(f.receipt().Steps, qualifiesForHardwareWait) {
				t.Fatalf("no step of the receipt waits for hardware, and the run returned %v", err)
			}
			if accepted := accept == "1"; (err == nil) != accepted || err != nil && !strings.Contains(err.Error(), "is waiting for hardware") {
				t.Errorf("the run returned %v", err)
			}
		})
	}
}

// The approval of a failure is a note in the receipt, and it lasts until the
// test fails again.
func TestAFailedExtraTestNeedsANoteEvenAfterItPasses(t *testing.T) {
	f := newSetsFixture(t)
	writeOverrideTestRules(t, f.base.directory)
	t.Chdir(f.base.directory)
	if err := f.start(false); err != nil {
		t.Fatal(err)
	}
	extra := fixtureExtraSteps(t)
	broken := extra[0]
	check := func(want string) {
		t.Helper()
		err := verifyExtraRows(f.receipt().Extra, extra, "")
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Fatalf("the receipt's extra results gave %v, want %q", err, want)
		}
	}
	note := func(step releaseStep, reason string) error {
		raw, err := json.Marshal([]extraFailureNote{{step, reason}})
		if err != nil {
			t.Fatal(err)
		}
		f.base.do[extraFailureNotes] = filepath.Join(f.base.directory, "notes.json")
		defer delete(f.base.do, extraFailureNotes)
		if err := os.WriteFile(f.base.do[extraFailureNotes], raw, 0o600); err != nil {
			t.Fatal(err)
		}
		return f.start(false)
	}
	f.fail(broken)
	if err := f.start(true); err == nil {
		t.Fatal("the extra set passed with a failed test")
	}
	check("Record what it was")
	f.base.do["FAIL_RUN"] = ""
	if err := f.start(true); err != nil {
		t.Fatal(err)
	}
	check("Record what it was")
	if err := note(extra[1], "A server lost power."); err == nil || !strings.Contains(err.Error(), "has no failure to record") {
		t.Errorf("a note for a test that passed returned %v", err)
	}
	if err := note(broken, "Approved by "+blockedReviewLogin+"."); err == nil || !strings.Contains(err.Error(), "public text") {
		t.Errorf("a private note returned %v", err)
	}
	if err := note(broken, "A server lost power. The repeat passed."); err != nil {
		t.Fatal(err)
	}
	check("")
	if notes := f.receipt().releaseNotes(); !strings.Contains(notes, broken.CLI+" "+broken.Step+" - A server lost power.") {
		t.Errorf("the release notes leave out the failure: %q", notes)
	}

	receipt := f.receipt()
	driver := hardwareReleaseDriver{directory: t.TempDir(), report: f.report}
	if err := driver.recordExtra(&receipt, releaseProofRow{releaseStep: broken, Status: proofFailed}, nil); err != nil {
		t.Fatal(err)
	}
	if err := verifyExtraRows(receipt.Extra, extra, ""); err == nil {
		t.Error("the note of an earlier failure excused a new one")
	}
}

func TestReleaseProofTakesAnyPartOfTheExtraSet(t *testing.T) {
	t.Parallel()
	extra := releaseStep{"tofu/1.13.11", testmatrix.PipelineKilledScaleTest}
	for _, tc := range []struct {
		name string
		rows []extraProofRow
		want string
	}{
		{"none run", nil, ""},
		{"one passed", []extraProofRow{{releaseStep: extra, Status: proofPassed}}, ""},
		{"one failed", []extraProofRow{{releaseStep: extra, Status: proofFailed, Failures: 1}}, "TestAccPipeline_KilledScaleFromZero on tofu/1.13.11 failed"},
		{"failed without a count", []extraProofRow{{releaseStep: extra, Status: proofFailed}}, "TestAccPipeline_KilledScaleFromZero on tofu/1.13.11 failed"},
		{"passed after a failure", []extraProofRow{{releaseStep: extra, Status: proofPassed, Failures: 1}}, "Record what it was"},
		{"failed and recorded", []extraProofRow{{releaseStep: extra, Status: proofFailed, Failures: 1, Note: "A server lost power."}}, ""},
		{"unknown status", []extraProofRow{{releaseStep: extra, Status: proofSkipped}}, `has status "skipped"`},
		{"unknown test", []extraProofRow{{releaseStep: releaseStep{extra.CLI, "TestAccPipeline_Unknown"}, Status: proofPassed}}, "unknown extra test"},
		{"listed twice", []extraProofRow{{releaseStep: extra, Status: proofPassed}, {releaseStep: extra, Status: proofPassed}}, "duplicate extra test"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fixture := syntheticProofCommit(t, func(_, hardware *proofRecordFixture) { hardware.Extra = tc.rows }, false)
			outputs := filepath.Join(t.TempDir(), "output")
			code, output := fixture.verifyWithEnv(t, true, "release-operator", env{"GITHUB_OUTPUT": outputs})
			if tc.want == "" && code != 0 || tc.want != "" && (code != 1 || !strings.Contains(output, tc.want)) {
				t.Fatalf("proof returned %d, want %q in\n%s", code, tc.want, output)
			}
			if tc.name == "failed and recorded" && !strings.Contains(string(readFile(t, outputs)), "A server lost power.") {
				t.Error("the release notes leave out the recorded failure")
			}
		})
	}
	kind := syntheticProofCommit(t, func(kind, _ *proofRecordFixture) {
		kind.Extra = []extraProofRow{{releaseStep: extra, Status: proofPassed}}
	}, false)
	if code, output := kind.verify(t, true, "release-operator"); code != 1 || !strings.Contains(output, "extra hardware tests") {
		t.Errorf("a kind receipt with extra hardware tests returned %d\n%s", code, output)
	}
}

// Between them, the two sets run every hardware test on every CLI version, and
// no pair twice.
func TestBothSetsCoverEveryTestOnEveryCLI(t *testing.T) {
	t.Parallel()
	clis, err := parseReleaseCLIs(proofWorkflowFixture)
	if err != nil {
		t.Fatal(err)
	}
	runs := map[releaseStep]int{}
	used := map[string]bool{}
	for _, step := range hardwareReleaseSteps(clis) {
		used[step.CLI] = true
	}
	for _, step := range hardwareExtraSteps(clis) {
		runs[step]++
	}
	for _, cli := range clis {
		if !used[cli] {
			t.Errorf("the required set never uses %s", cli)
		}
		if cli == hardwareTerraform {
			continue
		}
		want := append(slices.Clone(extraPipelineTests), stepSmoke)
		for _, tests := range hardwarePipelineGroups {
			for _, test := range tests {
				if !usesOtherCLIs(test) && !slices.Contains(want, test) {
					t.Errorf("the extra set leaves out %s", test)
				}
			}
		}
		for _, test := range want {
			if got := runs[releaseStep{cli, test}]; got != 1 {
				t.Errorf("%s runs %d times on %s, want once", test, got, cli)
			}
		}
	}
}

// A test that is part of a larger one has a slash in its name, which can't go
// into a log file's name.
func TestExtraTestThatIsPartOfAnotherRunsAlone(t *testing.T) {
	f := newSetsFixture(t)
	step := releaseStep{"terraform/1.16.7", testmatrix.PipelineDroppedDeleteTest}
	d := *f.base
	d.report = &lockedWriter{w: f.report}
	if _, err := runHardwareStep(t.Context(), &d, step); err != nil {
		t.Fatal(err)
	}
	raw := string(readFile(t, f.base.do["CALLS"]))
	if want := `RUN=^TestAccPipeline_UnansweredWrite\z/^delete-drop\z`; strings.Count(raw, "RUN=") != 1 || !strings.Contains(raw, want) {
		t.Errorf("make was asked for %s, want only %s", raw, want)
	}
}

func TestExtraOptionTakesOnlyClearValues(t *testing.T) {
	t.Parallel()
	for value, want := range map[string]bool{"": false, "0": false, "1": true} {
		if got, err := extraTestsWanted(env{extraCLITests: value}); err != nil || got != want {
			t.Errorf("%q runs the extra tests = %t, %v, want %t", value, got, err, want)
		}
	}
	if _, err := extraTestsWanted(env{extraCLITests: "yes"}); err == nil {
		t.Error("accepted an unclear value, which would quietly run nothing")
	}
}

func TestExtraNeedsFreshSweep(t *testing.T) {
	f := newSetsFixture(t)
	if err := f.start(false); err != nil {
		t.Fatal(err)
	}
	f.fail(releaseStep{hardwareTerraform, stepSweep})
	if err := f.start(true); err == nil {
		t.Fatal("failed sweep passed")
	}
	if _, err := os.Stat(filepath.Join(f.base.directory, hardwareProofFile)); !os.IsNotExist(err) {
		t.Fatal("receipt still available before sweep")
	}
	f.calls()
	delete(f.base.do, "FAIL_RUN")
	if err := f.start(true); err != nil {
		t.Fatal(err)
	}
	if got := f.calls(); len(got) != 1 || got[0].Step != stepSweep {
		t.Fatalf("resume ran %v", got)
	}
	f.receipt()
}
