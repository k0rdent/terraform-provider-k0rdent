package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func fixtureHardwareSteps() []releaseStep {
	return []releaseStep{
		{hardwareTerraform, "preflight"}, {hardwareTerraform, "upgrade"},
		{hardwareTerraform, "pipeline"}, {"terraform/1.17.2", "smoke"},
		{"tofu/1.13.11", "smoke"}, {"terraform/1.17.2", "pipeline"},
		{hardwareTerraform, "storage"}, {hardwareTerraform, "rest"}, {hardwareTerraform, "sweep"},
	}
}

func TestHardwareReleaseRequiresPipelineInputsBeforeCheckingCLIs(t *testing.T) {
	t.Parallel()
	for _, missing := range []string{"ACC_REAL_CLUSTER_TYPE", "ACC_REAL_WORKER_POOL"} {
		t.Run(missing, func(t *testing.T) {
			t.Parallel()
			directory := t.TempDir()
			settings := env{
				"K0RDENT_ENDPOINT":             "https://hardware.invalid",
				"K0RDENT_REGION":               "region",
				"K0RDENT_PROJECT":              "project",
				"REAL_API_CONFIRM":             "hardware.invalid",
				"REAL_API_KUBE_CONTEXT":        "hardware-fixture",
				"RELEASE_CLI_DIR":              directory,
				"RELEASE_PROOF_DIR":            directory,
				"ACC_REAL_TOKEN_SCOPE_PROJECT": "second-project",
				"ACC_REAL_CLUSTER_TYPE":        "cluster-type",
				"ACC_REAL_WORKER_POOL":         "workers",
			}
			delete(settings, missing)
			var stdout, stderr bytes.Buffer
			if code := run([]string{"hardware"}, settings, &stdout, &stderr); code != 1 ||
				!strings.Contains(stderr.String(), "set "+missing+" before running release hardware checks") {
				t.Fatalf("release hardware returned %d: %s", code, stderr.String())
			}
		})
	}
}

func TestHardwareResumeScopeIncludesEndpointPath(t *testing.T) {
	repo := t.TempDir()
	t.Chdir(repo)
	testGit(t, repo, "init", "-q")
	testGit(t, repo, "commit", "--allow-empty", "-qm", "Provider source")
	driverFor := func(endpoint string) *hardwareReleaseDriver {
		t.Helper()
		directory := t.TempDir()
		driver, err := newHardwareReleaseDriver(env{
			"K0RDENT_ENDPOINT":             endpoint,
			"K0RDENT_REGION":               "region",
			"K0RDENT_PROJECT":              "project",
			"REAL_API_CONFIRM":             "h",
			"REAL_API_KUBE_CONTEXT":        "hardware-fixture",
			"RELEASE_CLI_DIR":              directory,
			"RELEASE_PROOF_DIR":            directory,
			"ACC_REAL_TOKEN_SCOPE_PROJECT": "second-project",
			"ACC_REAL_CLUSTER_TYPE":        "cluster-type",
			"ACC_REAL_WORKER_POOL":         "workers",
		}, nil)
		if err != nil {
			t.Fatalf("new driver for %s: %v", endpoint, err)
		}
		return driver
	}
	a := driverFor("https://h/a/")
	b := driverFor("https://h/b/")
	if a.progress.Scope == b.progress.Scope {
		t.Errorf("endpoint paths produced the same resume scope %q", a.progress.Scope)
	}
}

func TestHardwareReleaseResumesOnTheTestedTree(t *testing.T) {
	repo := t.TempDir()
	proofDir := t.TempDir()
	t.Chdir(repo)
	testGit(t, repo, "init", "-q")
	testGit(t, repo, "commit", "--allow-empty", "-qm", "Provider source")
	testedCommit := testGit(t, repo, "rev-parse", "HEAD")
	testedTree := testGit(t, repo, "rev-parse", "HEAD^{tree}")
	preflight := releaseProofRow{releaseStep: releaseStep{hardwareTerraform, stepPreflight}, Status: proofPassed}
	oldProgress := hardwareProgress{Scope: "fixture-scope", Receipt: releaseReceipt{
		Version: 1, Environment: proofHardware, Commit: testedCommit, Steps: []releaseProofRow{preflight},
	}}
	if err := writeHardwareJSON(filepath.Join(proofDir, hardwareProgressFile), oldProgress); err != nil {
		t.Fatal(err)
	}
	testGit(t, repo, "commit", "--amend", "--allow-empty", "-qm", "Prepare provider source for landing")
	if commit := testGit(t, repo, "rev-parse", "HEAD"); commit == testedCommit {
		t.Fatal("fixture kept the original commit")
	}
	newDriver := func() hardwareReleaseDriver {
		tree := testGit(t, repo, "rev-parse", "HEAD^{tree}")
		return hardwareReleaseDriver{directory: proofDir, progress: hardwareProgress{
			Scope: oldProgress.Scope, Receipt: releaseReceipt{Version: treeReceiptVersion, Environment: proofHardware, Tree: tree},
		}}
	}
	driver := newDriver()
	if err := driver.restoreProgress(stepUpgrade); err != nil {
		t.Fatal(err)
	}
	receipt := driver.progress.Receipt
	if receipt.Version != treeReceiptVersion || receipt.Tree != testedTree || !slices.Equal(receipt.Steps, []releaseProofRow{preflight}) {
		t.Fatalf("restored the wrong progress: %+v", receipt)
	}

	if err := os.WriteFile(filepath.Join(repo, "source.txt"), []byte("changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	testGit(t, repo, "add", "source.txt")
	testGit(t, repo, "commit", "--amend", "-qm", "Prepare changed provider source")
	changed := newDriver()
	if err := changed.restoreProgress(stepUpgrade); err == nil || !strings.Contains(err.Error(), "different tree") {
		t.Fatalf("expected a different-tree error, got %v", err)
	}
}

func TestHardwareJournalRefusesSymlink(t *testing.T) {
	directory := t.TempDir()
	target := filepath.Join(directory, "target.jsonl")
	original := []byte("unchanged\n")
	if err := os.WriteFile(target, original, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(directory, "hardware-results.jsonl")); err != nil {
		t.Fatal(err)
	}
	driver := hardwareReleaseDriver{directory: directory}
	if err := driver.appendJournal(hardwareJournalEntry{Step: "preflight", Status: proofPassed}); err == nil {
		t.Fatal("appendJournal followed a symlink")
	}
	if got, err := os.ReadFile(target); err != nil || !bytes.Equal(got, original) {
		t.Errorf("symlink target = %q, %v, want %q", got, err, original)
	}
}

func TestOpenHardwareJournalRefusesSymlink(t *testing.T) {
	if hardwareJournalNoFollow == 0 {
		t.Skip("O_NOFOLLOW requires a Unix host")
	}
	directory := t.TempDir()
	target := filepath.Join(directory, "target.jsonl")
	original := []byte("unchanged\n")
	if err := os.WriteFile(target, original, 0o600); err != nil {
		t.Fatal(err)
	}
	journal := filepath.Join(directory, "hardware-results.jsonl")
	if err := os.Symlink(target, journal); err != nil {
		t.Fatal(err)
	}
	file, err := openHardwareJournal(journal)
	if err == nil {
		_ = file.Close()
		t.Fatal("openHardwareJournal followed a symlink")
	}
	if got, err := os.ReadFile(target); err != nil || !bytes.Equal(got, original) {
		t.Errorf("symlink target = %q, %v, want %q", got, err, original)
	}
}

func TestOpenHardwareJournalRefusesRelativeSymlink(t *testing.T) {
	if hardwareJournalNoFollow == 0 {
		t.Skip("O_NOFOLLOW requires a Unix host")
	}
	directory := t.TempDir()
	target := filepath.Join(directory, "target.jsonl")
	original := []byte("unchanged\n")
	if err := os.WriteFile(target, original, 0o600); err != nil {
		t.Fatal(err)
	}
	journal := filepath.Join(directory, "hardware-results.jsonl")
	if err := os.Symlink("target.jsonl", journal); err != nil {
		t.Fatal(err)
	}
	file, err := openHardwareJournal(journal)
	if err == nil {
		_ = file.Close()
		t.Fatal("openHardwareJournal followed a relative symlink")
	}
	if got, err := os.ReadFile(target); err != nil || !bytes.Equal(got, original) {
		t.Errorf("symlink target = %q, %v, want %q", got, err, original)
	}
}

func TestHardwareReleaseDecisionOrder(t *testing.T) {
	t.Parallel()
	steps := fixtureHardwareSteps()
	var sequence []releaseStep
	action := func(_ context.Context, step releaseStep) error {
		sequence = append(sequence, step)
		return nil
	}
	journal := func(row releaseProofRow, _ error) error {
		if row.Status != proofPassed {
			t.Errorf("unexpected status %+v", row)
		}
		return nil
	}
	if err := runHardwareRelease(t.Context(), steps, nil, "", action, journal); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(sequence, steps) {
		t.Fatalf("ran %v, want %v", sequence, steps)
	}
	var tiers []int
	for _, step := range sequence {
		tiers = append(tiers, hardwareTier(step))
	}
	if want := []int{1, 1, 1, 2, 2, 3, 3, 3, 0}; !slices.Equal(tiers, want) {
		t.Fatalf("tiers %v, want %v", tiers, want)
	}
}

func TestHardwareCapacityIsCheckedAgainBeforeDeferredPipelines(t *testing.T) {
	t.Parallel()
	var checked []string
	for _, step := range fixtureHardwareSteps() {
		if checksHardwareCapacity(step) {
			checked = append(checked, stageName(step))
		}
	}
	want := []string{"preflight", "smoke:terraform/1.17.2", "smoke:tofu/1.13.11", "pipeline:terraform/1.17.2", "rest"}
	if !slices.Equal(checked, want) {
		t.Fatalf("capacity checks = %v, want %v", checked, want)
	}
}

func TestHardwareReleaseSweepsAfterFailureAndCancellation(t *testing.T) {
	t.Parallel()
	steps := fixtureHardwareSteps()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	firstSmoke := steps[3]
	failure := errors.New("smoke interrupted")
	var executed []releaseStep
	action := func(ctx context.Context, step releaseStep) error {
		executed = append(executed, step)
		if step == firstSmoke {
			cancel()
			return failure
		}
		return ctx.Err()
	}
	var logged []releaseProofRow
	journal := func(row releaseProofRow, _ error) error {
		logged = append(logged, row)
		return nil
	}
	if err := runHardwareRelease(ctx, steps, nil, "", action, journal); !errors.Is(err, failure) {
		t.Fatalf("run error %v, want %v", err, failure)
	}
	want := append(slices.Clone(steps[:4]), steps[len(steps)-1])
	if !slices.Equal(executed, want) {
		t.Fatalf("ran %v, should stop after smoke and sweep: %v", executed, want)
	}
	if len(logged) != len(steps) || logged[3].Status != "failed" || logged[4].Status != "skipped" ||
		logged[len(logged)-1].Status != proofPassed {
		t.Fatalf("incomplete failure and sweep journal: %+v", logged)
	}
}

func TestHardwareTierThreeRecordsCapacityThenContinuesToSweep(t *testing.T) {
	t.Parallel()
	steps := fixtureHardwareSteps()
	waitingStep := steps[5]
	var rows []releaseProofRow
	err := runHardwareRelease(t.Context(), steps, nil, "", func(_ context.Context, step releaseStep) error {
		if step == waitingStep {
			return errHardwareCapacityInsufficient
		}
		return nil
	}, func(row releaseProofRow, _ error) error {
		rows = append(rows, row)
		return nil
	})
	if err != nil || len(rows) != len(steps) {
		t.Fatalf("release returned %v with results %v", err, rows)
	}
	if !qualifiesForHardwareWait(rows[5]) || rows[6].Status != proofPassed || rows[len(rows)-1].Status != proofPassed {
		t.Fatalf("failed to record and continue after the hardware wait: %v", rows)
	}
}

func TestHardwareReleaseResumesOnlyAfterPassedPrerequisites(t *testing.T) {
	t.Parallel()
	steps := fixtureHardwareSteps()
	from := stageName(steps[3])
	previous := []releaseProofRow{{releaseStep: steps[1], Status: proofPassed}}
	var executed []releaseStep
	action := func(_ context.Context, step releaseStep) error {
		executed = append(executed, step)
		return nil
	}
	journal := func(releaseProofRow, error) error { return nil }
	if err := runHardwareRelease(t.Context(), steps, previous, from, action, journal); err == nil || len(executed) > 0 {
		t.Fatalf("accepted a resume without pipeline proof: steps %v, error %v", executed, err)
	}
	previous = append(previous, releaseProofRow{releaseStep: steps[2], Status: proofPassed})
	if err := runHardwareRelease(t.Context(), steps, previous, from, action, journal); err != nil {
		t.Fatal(err)
	}
	want := append([]releaseStep{steps[0]}, steps[3:]...)
	if !slices.Equal(executed, want) {
		t.Fatalf("resumed with %v, want %v", executed, want)
	}
}

func TestReleaseDoesNotCreditSkippedOrMissingCases(t *testing.T) {
	t.Parallel()
	cases := []struct {
		stage  string
		report string
		passes bool
	}{
		{"pipeline", "--- PASS: TestAccPipeline_RetryWhileCreating (1.2s)\n--- PASS: TestAccPipeline_RecoverAfterRunnerLoss (0.1s)\n", true},
		{"pipeline", "--- PASS: TestAccPipeline_RetryWhileCreating (1.2s)\n--- SKIP: TestAccPipeline_RecoverAfterRunnerLoss (0.0s)\n", false},
		{"pipeline", "--- PASS: TestAccPipeline_RetryWhileCreating (1.2s)\n", false},
		{"pipeline", "--- PASS: TestAccPipeline_RetryWhileCreating (1.2s)\n--- PASS: TestAccPipeline_RecoverAfterRunnerLoss (0.1s)\nlandscape gap no-hosts: the scale back to zero is left out\n", false},
		{"pipeline", "ok ./internal/acceptance\n", false},
		{"smoke", "    --- PASS: TestAccAnAbsoluteClusterTypeCreates/cluster (1.2s)\n", true},
		{"smoke", "--- PASS: TestAccAnAbsoluteClusterTypeCreates/instance_group (1.2s)\n", false},
		{"upgrade", "    --- PASS: TestAccPipeline_UpgradeFromPreviousRelease/walkthrough/cluster (1.2s)\n", true},
	}
	index := []string{"TestAccPipeline_RetryWhileCreating", "TestAccPipeline_RecoverAfterRunnerLoss"}
	for _, c := range cases {
		err := verifyReleaseTestLog(c.stage, strings.NewReader(c.report), index)
		if (err == nil) != c.passes {
			t.Errorf("%s with %q: got %v, want pass = %v", c.stage, c.report, err, c.passes)
		}
	}
}

func TestTierDecisionsAreWrittenAtEachBoundary(t *testing.T) {
	t.Parallel()
	driver := hardwareReleaseDriver{steps: fixtureHardwareSteps()}
	for _, step := range driver.steps[:3] {
		driver.progress.Receipt.Steps = append(driver.progress.Receipt.Steps, releaseProofRow{releaseStep: step, Status: proofPassed})
	}
	if decision := driver.tierDecision(driver.steps[0]); decision != "" {
		t.Fatalf("preflight alone records a tier decision: %s", decision)
	}
	if decision := driver.tierDecision(driver.steps[2]); !strings.Contains(decision, "passed") {
		t.Fatalf("missing Tier 1 passing decision: %s", decision)
	}
	if decision := driver.tierDecision(driver.steps[4]); !strings.Contains(decision, "Tier 2 is incomplete") {
		t.Fatalf("missing Tier 2 incomplete decision: %s", decision)
	}
}

func TestKindPipelineReservationCasesSelectBothFailedCreateVariants(t *testing.T) {
	t.Parallel()
	ordinary := "TestAccPipeline_DeleteWithARefusedVersion"
	scale := "TestAccPipeline_ScalesAnEmptyPoolUpAndBackToZero"
	variant := pipelineFailedCreate + "/replace-destroy"
	if kindNeedsReservations(ordinary) || !kindNeedsReservations(scale) || !kindNeedsReservations(variant) {
		t.Fatal("ordinary and reservation-dependent pipeline cases used the wrong catalog")
	}
	cases := []string{scale, pipelineFailedCreate, pipelineFailedCreate + "/adopt-destroy", variant}
	want := "RUN=^(" + pipelineFailedCreate + "|" + scale + ")$$"
	if got := pipelineAcceptanceSelector(cases); got != want {
		t.Fatalf("reservation suite selector = %s, want %s", got, want)
	}
}

func TestReleasePipelineRequiresASecondProject(t *testing.T) {
	t.Parallel()
	for _, project := range []string{"", "main-project", "other-project"} {
		err := requirePipelineScopeProject(env{"K0RDENT_PROJECT": "main-project", pipelineScopeProject: project})
		if (err == nil) != (project == "other-project") {
			t.Errorf("secondary project %q returned %v", project, err)
		}
	}
}

func TestReleasePipelineRequiresEveryTokenScope(t *testing.T) {
	t.Parallel()
	required := []string{pipelineTokenScope, pipelineTokenScope + "/id", pipelineTokenScope + "/project", pipelineTokenScope + "/region"}
	var output strings.Builder
	for _, name := range required[:3] {
		output.WriteString("--- PASS: " + name + " (0.1s)\n")
	}
	if err := verifyReleaseTestLog(stepPipeline, strings.NewReader(output.String()), required); err == nil ||
		!strings.Contains(err.Error(), pipelineTokenScope+"/region") {
		t.Fatalf("pipeline accepted a missing region case: %v", err)
	}
	output.WriteString("--- PASS: " + pipelineTokenScope + "/region (0.1s)\n")
	if err := verifyReleaseTestLog(stepPipeline, strings.NewReader(output.String()), required); err != nil {
		t.Fatal(err)
	}
}

func TestHardwareEventsOnlyIncludeTheFailureWindow(t *testing.T) {
	t.Parallel()
	since := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	until := since.Add(time.Minute)
	input := []byte(`{"items":[
	{"message":"old","eventTime":"2026-12-01T11:59:00Z"},
	{"message":"new replica event","series":{"lastObservedTime":"2026-12-01T12:00:30Z"}},
	{"message":"new singular event","lastTimestamp":"2026-12-01T12:00:50Z"},
	{"message":"future","eventTime":"2026-12-01T12:01:10Z"}
	]}`)
	got, err := recentHardwareEvents(input, since, until)
	if err != nil || len(got) != 2 || !strings.Contains(string(got[0]), "new replica event") ||
		!strings.Contains(string(got[1]), "new singular event") {
		t.Fatalf("filtered hardware events = %q, error %v", got, err)
	}
}

func TestReservedKindRequiresBothEmptyPoolChecksOnAffectedAPI(t *testing.T) {
	const affected = "✓ the stack runs API v1.3.1-rc.4\n"
	const fixed = "✓ the stack runs API v1.4.0\n"
	const guard = "empty-pool guard on gpu-worker warned and refused before any cluster write\n"
	const probe = "expected platform failure waiting on item 22: gpu-worker returned INTERNAL after its scale write\n"
	for _, tc := range []struct {
		name, log       string
		waiting, failed bool
	}{
		{"affected API with both results", affected + guard + probe, true, false},
		{"missing guard", affected + probe, false, true},
		{"missing probe", affected + guard, false, true},
		{"ordinary fixed API success", fixed, false, false},
		{"fixed API cannot claim platform wait", fixed + guard + probe, false, true},
		{"no API version", guard + probe, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			waiting, err := kindEmptyPoolEvidence(strings.NewReader(tc.log))
			if waiting != tc.waiting || (err != nil) != tc.failed {
				t.Fatalf("waiting: %t, error: %v", waiting, err)
			}
		})
	}
}
