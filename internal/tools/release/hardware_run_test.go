package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
)

func fixtureHardwareSteps() []releaseStep {
	return hardwareReleaseSteps([]string{hardwareTerraform, "terraform/1.17.2", "tofu/1.13.11"})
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
	if err := os.WriteFile(".go-release-version", []byte(strings.TrimPrefix(runtime.Version(), "go")), 0o600); err != nil {
		t.Fatal(err)
	}
	testGit(t, repo, "add", ".go-release-version")
	testGit(t, repo, "commit", "-qm", "Provider source")
	driverFor := func(endpoint, source string) *hardwareReleaseDriver {
		t.Helper()
		directory := t.TempDir()
		driver, err := newHardwareReleaseDriver(env{
			"K0RDENT_ENDPOINT":             endpoint,
			"K0RDENT_REGION":               "region",
			"K0RDENT_PROJECT":              "project",
			"REAL_API_CONFIRM":             "h",
			"REAL_API_CAPACITY_SOURCE":     source,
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
	a := driverFor("https://h/a/", "")
	b := driverFor("https://h/b/", "")
	reserved := driverFor("https://h/a/", "org-machines")
	if a.progress.Receipt.CapacitySource != fixtureCapacitySource || reserved.progress.Receipt.CapacitySource != "org-machines" {
		t.Fatalf("default receipt source = %q, reserved = %q", a.progress.Receipt.CapacitySource, reserved.progress.Receipt.CapacitySource)
	}
	if a.progress.Scope == b.progress.Scope {
		t.Errorf("endpoint paths produced the same resume scope %q", a.progress.Scope)
	}
}

func TestReleaseProofDirectoryMustBeIgnoredInsideTheCheckout(t *testing.T) {
	repo := t.TempDir()
	cliDir := t.TempDir()
	t.Chdir(repo)
	clearScratchGitEnvironment(t)
	testGit(t, repo, "init", "-q")
	testGit(t, repo, "commit", "--allow-empty", "-qm", "Provider source")
	inputs := func(directory string) env {
		return env{"RELEASE_PROOF_DIR": directory, "RELEASE_CLI_DIR": cliDir}
	}

	unignored := filepath.Join(repo, "local-proof")
	if _, _, _, err := releaseRunInputs(inputs(unignored), proofHardware); err == nil ||
		!strings.Contains(err.Error(), "Git-ignored") {
		t.Fatalf("unignored in-checkout proof directory returned %v", err)
	}
	if _, err := os.Stat(unignored); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("validation created the rejected proof directory: %v", err)
	}

	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("ignored-proof/\ntracked-proof/\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	testGit(t, repo, "add", ".gitignore")
	testGit(t, repo, "commit", "-qm", "Ignore local proof directories")
	ignored := filepath.Join(repo, "ignored-proof")
	if _, _, _, err := releaseRunInputs(inputs(ignored), proofHardware); err != nil {
		t.Fatalf("ignored empty proof directory was rejected: %v", err)
	}
	if err := os.WriteFile(filepath.Join(ignored, hardwareProgressFile), []byte("progress"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := releaseRunInputs(inputs(ignored), proofHardware); err != nil {
		t.Fatalf("ignored proof directory could not resume: %v", err)
	}

	tracked := filepath.Join(repo, "tracked-proof")
	if err := os.Mkdir(tracked, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tracked, "proof.json"), []byte("tracked"), 0o600); err != nil {
		t.Fatal(err)
	}
	testGit(t, repo, "add", "-f", "tracked-proof/proof.json")
	testGit(t, repo, "commit", "-qm", "Track a proof fixture")
	if _, _, _, err := releaseRunInputs(inputs(tracked), proofHardware); err == nil ||
		!strings.Contains(err.Error(), "tracked files") {
		t.Fatalf("ignored proof directory with tracked files returned %v", err)
	}
}

func TestReleaseProofDirectoryRejectsCaseAliasOfCheckout(t *testing.T) {
	parent := t.TempDir()
	repo := filepath.Join(parent, "Checkout")
	if err := os.Mkdir(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(parent, "checkout")
	if _, err := os.Stat(alias); errors.Is(err, os.ErrNotExist) {
		t.Skip("fixture requires a case-insensitive filesystem")
	} else if err != nil {
		t.Fatal(err)
	}
	t.Chdir(repo)
	clearScratchGitEnvironment(t)
	testGit(t, repo, "init", "-q")
	testGit(t, repo, "commit", "--allow-empty", "-qm", "Provider source")
	proof := filepath.Join(alias, "local-proof")
	_, _, _, inputErr := releaseRunInputs(env{"RELEASE_PROOF_DIR": proof, "RELEASE_CLI_DIR": t.TempDir()}, proofHardware)
	if inputErr == nil || !strings.Contains(inputErr.Error(), "Git-ignored") {
		t.Errorf("unignored proof under the checkout case alias returned %v, want early refusal", inputErr)
	}
	if _, err := os.Stat(proof); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("validation created the rejected proof directory: stat returned %v", err)
	}
	if err := os.WriteFile(".gitignore", []byte("Proof/\nproof/\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir("Proof", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join("Proof", "journal.jsonl"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	testGit(t, repo, "add", "-f", "Proof/journal.jsonl")
	testGit(t, repo, "add", ".gitignore")
	testGit(t, repo, "commit", "-qm", "Track a path in the proof directory")
	if err := validateReleaseProofDirectory(filepath.Join(repo, "proof")); err == nil || !strings.Contains(err.Error(), "tracked files") {
		t.Errorf("validation accepted the case alias of a directory with a tracked journal: %v", err)
	}
}

func clearScratchGitEnvironment(t *testing.T) {
	t.Helper()
	for _, name := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE"} {
		t.Setenv(name, "")
		if err := os.Unsetenv(name); err != nil {
			t.Fatal(err)
		}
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
	run := &scriptedRun{}
	if err := run.start(t, "", nil); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(run.executed, steps) {
		t.Fatalf("ran %v, want %v", run.executed, steps)
	}
	var tiers []int
	for _, step := range run.executed {
		if row := run.row(step); row.Status != proofPassed {
			t.Errorf("unexpected status %+v", row)
		}
		tiers = append(tiers, hardwareTier(step))
	}
	if want := []int{1, 1, 1, 1, 1, 1, 1, 1, 1, 3, 3, 1, 0}; !slices.Equal(tiers, want) {
		t.Fatalf("tiers %v, want %v", tiers, want)
	}
}

func TestHardwareCapacityIsCheckedForEveryCreatingStage(t *testing.T) {
	t.Parallel()
	for _, step := range append(fixtureHardwareSteps(), releaseStep{"terraform/1.17.2", stepSmoke}) {
		run := &scriptedRun{full: true}
		var err error
		if step.Step == stepSweep {
			err = (&hardwareRun{runner: run, journal: run.journal}).sweep(t.Context(), step)
		} else {
			_, err = runHardwareStep(t.Context(), run, step)
		}
		refused := errors.Is(err, errHardwareCapacityInsufficient) && len(run.executed) == 0
		if refused == (step.Step == stepSweep) {
			t.Errorf("%s on a full landscape ran %v and returned %v", stageName(step), run.executed, err)
		}
	}
}

func TestExtraTestChecksCapacityThroughDriver(t *testing.T) {
	driver := hardwarePlatformDriver(t, 3, 0)
	delete(driver.do, "REAL_API_ORGANIZATION_ID")
	_, err := runHardwareStep(t.Context(), driver, releaseStep{CLI: "terraform/1.17.2", Step: pipelineTestPrefix + "AdoptBeforeDestroy"})
	if err == nil || !strings.Contains(err.Error(), "REAL_API_ORGANIZATION_ID and K0RDENT_PROJECT must be organization and project IDs") {
		t.Fatalf("the extra test returned %v, want the quota configuration error", err)
	}
	if _, err := os.Stat(driver.do["CALLS"]); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the extra test invoked make despite the quota error: %v", err)
	}
}

func TestKindReleaseAndFixtureUseTheSameGatewayValidation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, endpoint string
		valid          bool
	}{
		{"valid origin", "http://localhost:14000", true},
		{"valid IPv4 origin", "http://127.0.0.1:14000", true},
		{"valid IPv6 origin", "http://[::1]:14000", true},
		{"HTTPS origin", "https://localhost:14000", false},
		{"other loopback address", "http://127.0.0.2:14000", false},
		{"uppercase localhost", "http://LOCALHOST:14000", false},
		{"trailing slash", "http://localhost:14000/", false},
		{"missing port", "http://localhost", false},
		{"invalid port", "http://localhost:7999", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			releaseErr := startKindRelease(t.Context(), env{"K0RDENT_ENDPOINT": tc.endpoint}, io.Discard)
			wantReleaseError := "require a loopback API endpoint"
			if tc.valid {
				wantReleaseError = "set REAL_API_KUBE_CONTEXT"
			}
			_, fixtureErr := readKindFixtureTarget(env{
				"K0RDENT_ENDPOINT": tc.endpoint, "REAL_API_KUBE_CONTEXT": "kind-release",
				"K0RDENT_REGION": "local", "K0RDENT_PROJECT": "fixture-project",
			})
			if releaseErr == nil || !strings.Contains(releaseErr.Error(), wantReleaseError) || (fixtureErr == nil) != tc.valid {
				t.Fatalf("release error = %v, fixture error = %v, want release error containing %q and valid = %t", releaseErr, fixtureErr, wantReleaseError, tc.valid)
			}
		})
	}
}

func TestHardwareReleaseRejectsLoopbackIndependentOfKindGatewayRules(t *testing.T) {
	t.Parallel()
	for _, target := range []string{
		"https://localhost", "https://127.0.0.2:7999", "https://[::1]:14000/", "https://LOCALHOST:14000",
	} {
		t.Run(target, func(t *testing.T) {
			endpoint, err := url.Parse(target)
			if err != nil {
				t.Fatal(err)
			}
			_, err = newHardwareReleaseDriver(env{
				"K0RDENT_ENDPOINT": target, "REAL_API_CONFIRM": endpoint.Host,
			}, io.Discard)
			if err == nil || !strings.Contains(err.Error(), "HTTPS hardware API origin") {
				t.Fatalf("hardware endpoint validation returned %v, want loopback refusal", err)
			}
		})
	}
}

func TestHardwareReleaseSweepsAfterFailureAndCancellation(t *testing.T) {
	t.Parallel()
	steps := fixtureHardwareSteps()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	failing := slices.IndexFunc(steps, func(step releaseStep) bool { return step.Step == stepPipelineRecovery })
	failure := errors.New("recovery interrupted")
	run := &scriptedRun{results: map[releaseStep][]error{steps[failing]: {failure}}, before: map[releaseStep]func(){steps[failing]: cancel}}
	if err := run.startWith(ctx, "", nil); !errors.Is(err, failure) {
		t.Fatalf("run error %v, want %v", err, failure)
	}
	want := append(slices.Clone(steps[:failing+1]), steps[len(steps)-1])
	if !slices.Equal(run.executed, want) {
		t.Fatalf("ran %v, should stop after recovery and sweep: %v", run.executed, want)
	}
	if len(run.rows) != len(steps) || run.rows[failing].Status != proofFailed || run.rows[failing+1].Status != proofSkipped ||
		run.rows[len(run.rows)-1].Status != proofPassed {
		t.Fatalf("incomplete failure and sweep journal: %+v", run.rows)
	}
}

func TestHardwareTierThreeRecordsCapacityThenContinuesToSweep(t *testing.T) {
	t.Parallel()
	steps := fixtureHardwareSteps()
	waiting := slices.IndexFunc(steps, func(step releaseStep) bool { return step.Step == stepStorage })
	run := &scriptedRun{results: map[releaseStep][]error{steps[waiting]: {errHardwareCapacityInsufficient}}}
	if err := run.start(t, "", nil); err != nil || len(run.rows) != len(steps) {
		t.Fatalf("release returned %v with results %v", err, run.rows)
	}
	if !qualifiesForHardwareWait(run.rows[waiting]) || run.rows[waiting+1].Status != proofPassed || run.rows[len(run.rows)-1].Status != proofPassed {
		t.Fatalf("failed to record and continue after the hardware wait: %v", run.rows)
	}
}

func TestHardwareReleaseResumesOnlyAfterPassedPrerequisites(t *testing.T) {
	t.Parallel()
	steps := fixtureHardwareSteps()
	resumed := slices.IndexFunc(steps, func(step releaseStep) bool { return step.Step == stepStorage })
	previous := passedRows(steps[1 : resumed-1])
	refused := &scriptedRun{}
	if err := refused.start(t, stepStorage, previous); err == nil || len(refused.executed) > 0 {
		t.Fatalf("accepted a resume without upgrade-scale proof: steps %v, error %v", refused.executed, err)
	}
	run := &scriptedRun{}
	if err := run.start(t, stepStorage, passedRows(steps[1:resumed])); err != nil {
		t.Fatal(err)
	}
	if want := append([]releaseStep{steps[0], upgradeStep}, steps[resumed:]...); !slices.Equal(run.executed, want) {
		t.Fatalf("resumed with %v, want %v", run.executed, want)
	}
}

// The hardware steps split the upgrade tests between them, and kind runs all of
// it in one. An inherited DIRS can't narrow either.
func TestReleaseUpgradeRunsTheFullSuiteWithAReleaseDeadline(t *testing.T) {
	const (
		upgrade = "UPGRADE_RUN=TestAccPipeline_UpgradeFromPreviousRelease"
		cluster = "UPGRADE_RUN=TestAccPipeline_PreviousReleaseCluster"
	)
	hardware := func(step string) func(context.Context, *hardwareReleaseDriver) error {
		return func(ctx context.Context, driver *hardwareReleaseDriver) error {
			_, err := runHardwareStep(ctx, driver, releaseStep{CLI: hardwareTerraform, Step: step})
			return err
		}
	}
	for _, tc := range []struct {
		name string
		run  func(context.Context, *hardwareReleaseDriver) error
		want []string
		wait string
	}{
		{"hardware first step", hardware("upgrade"), []string{cluster, "DIRS=cluster", "UPGRADE_EXCEPT="}, "40h"},
		{"hardware other directories", hardware("upgrade-walkthroughs"), []string{upgrade, "DIRS=", "UPGRADE_EXCEPT=cluster full network"}, "40h"},
		{"kind", func(ctx context.Context, driver *hardwareReleaseDriver) error {
			_, err := runKindReleaseStep(ctx, driver, "localhost", releaseStep{CLI: hardwareTerraform, Step: stepUpgrade})
			return err
		}, []string{"UPGRADE_RUN=", "DIRS=", "UPGRADE_EXCEPT="}, "24h"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			directory := t.TempDir()
			record := filepath.Join(directory, "make-args")
			makeScript := "#!/bin/sh\n" +
				"printf '%s\\n' \"$@\" > \"$RECORD_ARGS\"\n" +
				"cat <<'RESULTS'\n" + upgradePassLog() + "RESULTS\n"
			if err := os.WriteFile(filepath.Join(directory, "make"), []byte(makeScript), 0o700); err != nil {
				t.Fatal(err)
			}
			driver := hardwarePlatformDriver(t, 3, 0)
			path := directory + string(os.PathListSeparator) + os.Getenv("PATH")
			t.Setenv("PATH", path)
			driver.do["PATH"] = path
			driver.do["RECORD_ARGS"] = record
			driver.do["REAL_API_CONFIRM"] = "hardware.invalid"
			driver.do["DIRS"] = "full"
			if err := tc.run(t.Context(), driver); err != nil {
				t.Fatal(err)
			}
			args := strings.Fields(strings.ReplaceAll(string(readFile(t, record)), "\n", " "))
			raw := string(readFile(t, record))
			if !strings.Contains(raw, "TESTACC_FLAGS=-count=1 -timeout "+tc.wait+" -parallel 8 -v\n") {
				t.Errorf("make arguments lack the release timeout and verbose flags: %q", args)
			}
			var selected []string
			for line := range strings.SplitSeq(raw, "\n") {
				if name, _, _ := strings.Cut(line, "="); name == "UPGRADE_RUN" || name == "DIRS" || name == "UPGRADE_EXCEPT" {
					selected = append(selected, line)
				}
			}
			if !slices.Equal(selected, tc.want) {
				t.Errorf("make selected %q, want %q", selected, tc.want)
			}
		})
	}
}

const partsOffPassed = "    --- PASS: TestAccPipeline_UpgradeFromPreviousRelease/walkthrough/full-everything/optional-parts-off (1s)\n"

func TestHardwareUpgradeRecordsStorageSkip(t *testing.T) {
	log := "    upgrade_test.go:12: " + realapi.UpgradeStorageSkip + "\n" +
		"    --- PASS: TestAccPipeline_UpgradeFromPreviousRelease/walkthrough/full-everything (1.2s)\n    --- PASS: TestAccPipeline_UpgradeFromPreviousRelease/walkthrough/full-everything/destroy-without-token (1s)\n" + partsOffPassed
	driver, _ := previousReleaseMake(t, log)
	step := releaseStep{CLI: hardwareTerraform, Step: stepUpgradeWalkthroughs}
	passed, err := runHardwareStep(t.Context(), driver, step)
	if err != nil {
		t.Fatal(err)
	}
	if err := driver.record(passed, nil); err != nil {
		t.Fatal(err)
	}
	row := driver.progress.Receipt.Steps[0]
	journal := readFile(t, filepath.Join(driver.directory, "hardware-results.jsonl"))
	if row.Status != proofPassed || row.WaitingForHardware || row.Reason != realapi.UpgradeStorageSkip || !bytes.Contains(journal, []byte(row.Reason)) {
		t.Fatalf("upgrade did not record the file store exception: %+v, journal %s", row, journal)
	}
}

func TestReleaseDoesNotCreditSkippedOrMissingCases(t *testing.T) {
	t.Parallel()
	var driver hardwareReleaseDriver
	const (
		partial  = "coverage not checked: DIRS runs only some directories\n"
		workflow = "    --- PASS: TestAccPipeline_UpgradeFromPreviousRelease/walkthrough/cluster/token-adoption-and-destroy (1.2s)\n"
		scale    = "    --- PASS: TestAccPipeline_ScaleAClusterFromThePreviousRelease/walkthrough/cluster/scale-token-move-and-destroy (1.2s)\n    --- PASS: TestAccPipeline_ScaleAClusterFromThePreviousRelease/walkthrough/cluster/scale-token-move-and-destroy/resize-without-token (1s)\n"
		others   = partsOffPassed + "    --- PASS: TestAccPipeline_UpgradeFromPreviousRelease/walkthrough/full-everything (1.2s)\n    --- PASS: TestAccPipeline_UpgradeFromPreviousRelease/walkthrough/full-everything/destroy-without-token (1s)\n"
	)
	oldCluster := "--- PASS: " + strings.Join(upgradeReleaseCases[stepUpgrade], " (1s)\n--- PASS: ") + " (1s)\n"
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
		{"smoke", "    --- PASS: TestAccCluster_AbsoluteClusterTypeCreates/cluster (1.2s)\n", true},
		{"smoke", "    --- PASS: TestAccAnAbsoluteClusterTypeCreates/cluster (1.2s)\n", false},
		{"smoke", "--- PASS: TestAccCluster_AbsoluteClusterTypeCreates/instance_group (1.2s)\n", false},
		{"upgrade", partial + oldCluster, true},
		{"upgrade", workflow, false},
		{"upgrade", strings.Replace(oldCluster, "--- PASS: TestAccPipeline_PreviousReleaseCluster/walkthrough/cluster/one-cluster/resize", "--- SKIP: TestAccPipeline_PreviousReleaseCluster/walkthrough/cluster/one-cluster/resize", 1), false},
		{"upgrade", "    --- PASS: TestAccPipeline_UpgradeFromPreviousRelease/walkthrough/cluster (1.2s)\n", false},
		{"networks", "    --- PASS: TestAccPipeline_UpgradeFromPreviousRelease/walkthrough/network (1s)\n" + partial, true},
		{"networks", partial, false},
		{"upgrade-walkthroughs", others, true},
		{"upgrade-walkthroughs", partial + others, false},
		{"upgrade-walkthroughs", workflow, false},
		{"kind upgrade", workflow + scale, true},
		{"kind upgrade", workflow, false},
		{"kind upgrade", scale, false},
		{"kind upgrade", partial + workflow + scale, false},
	}
	index := []string{"TestAccPipeline_RetryWhileCreating", "TestAccPipeline_RecoverAfterRunnerLoss"}
	for _, c := range cases {
		err := driver.verifyReleaseTestLog(c.stage, strings.NewReader(c.report), index)
		if (err == nil) != c.passes {
			t.Errorf("%s with %q: got %v, want pass = %v", c.stage, c.report, err, c.passes)
		}
	}
}

func TestHardwareSmokeSelectsAnExistingAcceptanceCase(t *testing.T) {
	t.Parallel()
	cmd := exec.Command("go", "test", "./internal/acceptance", "-list", "^TestAcc.*AbsoluteClusterTypeCreates$")
	cmd.Dir = "../../.."
	cmd.Env = append(os.Environ(), "TF_ACC=")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("list absolute cluster type acceptance tests: %v\n%s", err, out)
	}
	var listed []string
	for line := range strings.SplitSeq(string(out), "\n") {
		if strings.HasPrefix(line, "TestAcc") {
			listed = append(listed, line)
		}
	}
	if len(listed) != 1 {
		t.Fatalf("listed %v, want one absolute cluster type acceptance test", listed)
	}
	source, err := os.ReadFile("hardware_actions.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"RUN=^" + listed[0] + "$$/^cluster$$", `"` + listed[0] + `/cluster"`} {
		if !strings.Contains(string(source), want) {
			t.Errorf("hardware smoke does not use listed acceptance case %s: missing %q", listed[0], want)
		}
	}
}

// Steps end in any order, so a tier is settled by whichever of its steps ends
// last.
func TestTierDecisionsAreWrittenOnceATierIsComplete(t *testing.T) {
	t.Parallel()
	driver := hardwareReleaseDriver{steps: fixtureHardwareSteps()}
	passed := passedRows(driver.steps)
	keep := func(names ...string) releaseProofRow {
		var last releaseProofRow
		for _, row := range passed {
			if slices.Contains(names, row.Step) {
				driver.keepRow(row)
				last = row
			}
		}
		return last
	}
	late := stepUpgradeWalkthroughs
	early := slices.DeleteFunc(slices.Clone(hardwareStages), func(name string) bool { return name == late })
	if decision := driver.tierDecision(keep(early...)); decision != "" {
		t.Fatalf("a tier was settled without %s: %s", late, decision)
	}
	failed := releaseProofRow{releaseStep: keep(late).releaseStep, Status: proofFailed}
	driver.keepRow(failed)
	if decision := driver.tierDecision(failed); !strings.Contains(decision, "Tier 1 is incomplete") {
		t.Fatalf("missing Tier 1 incomplete decision: %s", decision)
	}
	decision := driver.tierDecision(keep(late))
	for _, want := range []string{"The required pipeline and state upgrade passed.", "Every required hardware step passed."} {
		if !strings.Contains(decision, want) {
			t.Errorf("the last step to pass settled %q, want %q in it", decision, want)
		}
	}
	waiting := releaseProofRow{releaseStep: keep(stepStorage).releaseStep, Status: proofFailed, WaitingForHardware: true, Reason: "no share types"}
	driver.keepRow(waiting)
	if decision := driver.tierDecision(waiting); !strings.Contains(decision, "waiting on hardware for storage") {
		t.Errorf("a step that waits settled %q", decision)
	}
	missing := keep(stepRest)
	missing.PoolGrowth = ""
	driver.keepRow(missing)
	if decision := driver.tierDecision(waiting); decision != "" {
		t.Errorf("settled without a worker growth result: %q", decision)
	}
}

func TestKindPipelineDispatchUsesRequiredCatalogs(t *testing.T) {
	t.Parallel()
	scale := "TestAccPipeline_ScalesAnEmptyPoolUpAndBackToZero"
	variant := pipelineFailedCreate + "/replace-destroy"
	for _, tc := range []struct{ name, mode string }{
		{"TestAccPipeline_DeleteWithARefusedVersion", ""},
		{"TestAccPipeline_UnansweredWrite", ""},
		{"TestAccPipeline_KilledUpdate", kindFixtureKilledUpdate},
		{"TestAccPipeline_KilledScaleFromZero", kindFixtureKilledUpdate},
		{scale, kindFixtureRun},
		{pipelineFailedCreate + "/adopt-destroy", kindFixtureRun},
		{variant, kindFixtureRun},
	} {
		if got := kindPipelineFixtureMode(tc.name); got != tc.mode {
			t.Errorf("%s fixture mode = %q, want %q", tc.name, got, tc.mode)
		}
	}
	cases := []string{scale, pipelineFailedCreate, pipelineFailedCreate + "/adopt-destroy", variant}
	want := "RUN=^(" + pipelineFailedCreate + "|" + scale + `)\z`
	if got := pipelineAcceptanceSelector(cases); got != want {
		t.Fatalf("reservation suite selector = %s, want %s", got, want)
	}
}

func TestReleasePipelineRequiresEveryTokenScope(t *testing.T) {
	t.Parallel()
	var driver hardwareReleaseDriver
	required := []string{pipelineTokenScope, pipelineTokenScope + "/id", pipelineTokenScope + "/project", pipelineTokenScope + "/region"}
	var output strings.Builder
	for _, name := range required[:3] {
		output.WriteString("--- PASS: " + name + " (0.1s)\n")
	}
	if err := driver.verifyReleaseTestLog(stepPipeline, strings.NewReader(output.String()), required); err == nil ||
		!strings.Contains(err.Error(), pipelineTokenScope+"/region") {
		t.Fatalf("pipeline accepted a missing region case: %v", err)
	}
	output.WriteString("--- PASS: " + pipelineTokenScope + "/region (0.1s)\n")
	if err := driver.verifyReleaseTestLog(stepPipeline, strings.NewReader(output.String()), required); err != nil {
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
	var response struct {
		Items []json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(input, &response); err != nil {
		t.Fatal(err)
	}
	got, err := recentHardwareEvents(response.Items, since, until)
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
		{"fixed API with a long diagnostic", strings.Repeat("x", 70<<10) + "\n" + fixed, false, false},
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
