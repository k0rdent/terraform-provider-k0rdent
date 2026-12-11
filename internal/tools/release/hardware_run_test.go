package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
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

func TestDeferredPipelineChecksCapacityThroughDriver(t *testing.T) {
	makeDir := t.TempDir()
	marker := filepath.Join(t.TempDir(), "make-called")
	script := "#!/bin/sh\n: > \"$MAKE_MARKER\"\n"
	if err := os.WriteFile(filepath.Join(makeDir, "make"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	path := makeDir + string(os.PathListSeparator) + os.Getenv("PATH")
	t.Setenv("PATH", path)
	t.Setenv("MAKE_MARKER", marker)
	t.Setenv("REAL_API_VERSION", "v1.3.0")
	settings := env{"PATH": path, "MAKE_MARKER": marker}
	var report bytes.Buffer
	driver := hardwareReleaseDriver{do: settings, directory: t.TempDir(), cliDir: t.TempDir(), report: &report}
	err := driver.run(t.Context(), releaseStep{CLI: "terraform/1.17.2", Step: stepPipeline})
	if err == nil || !strings.Contains(err.Error(), "REAL_API_ORGANIZATION_ID and K0RDENT_PROJECT must be organization and project IDs") {
		t.Fatalf("deferred pipeline returned %v, want the quota configuration error", err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("deferred pipeline invoked make despite the quota error: %v", err)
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

func TestHardwareRestWaitsForUnavailableStorage(t *testing.T) {
	makeDir := t.TempDir()
	script := "#!/bin/sh\n: > \"$MAKE_MARKER\"\n"
	if err := os.WriteFile(filepath.Join(makeDir, "make"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	path := makeDir + string(os.PathListSeparator) + os.Getenv("PATH")
	t.Setenv("PATH", path)
	for _, stepName := range []string{stepStorage, stepRest} {
		t.Run(stepName, func(t *testing.T) {
			makeMarker := filepath.Join(t.TempDir(), "make-called")
			quota := hardwareQuotaHTTP(t, "8")
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET /v1/regions/region-a/compute/cluster-types/fixture-type":
					w.Header().Set("Content-Type", "application/json")
					if _, writeErr := w.Write([]byte(`{"status":"available","nodePools":[{"role":"worker"}]}`)); writeErr != nil {
						t.Errorf("writing test response: %v", writeErr)
					}
				case "GET /v1/regions/region-a/storage/share-types":
					var entries string
					const inactive = `{"state":"creating"}`
					switch r.URL.Query().Get("offset") {
					case "", "0":
						entries = strings.Repeat(inactive+",", 499) + inactive
					case "500":
						entries = inactive
					default:
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					if _, writeErr := w.Write([]byte(`{"shareTypes":[` + entries + `],"totalCount":501}`)); writeErr != nil {
						t.Errorf("writing test response: %v", writeErr)
					}
				default:
					quota.ServeHTTP(w, r)
				}
			}))
			t.Cleanup(api.Close)
			prom := httptest.NewServer(hardwareCapacityHTTP(t, []int{8}, 0, ""))
			t.Cleanup(prom.Close)
			settings := hardwarePreflightEnv(api.URL, prom.URL)
			settings["REAL_API_CLUSTER_TYPE"] = "fixture-type"
			settings["PATH"] = path
			settings["MAKE_MARKER"] = makeMarker
			var report bytes.Buffer
			driver := hardwareReleaseDriver{do: settings, directory: t.TempDir(), cliDir: t.TempDir(), report: &report}
			err := driver.run(t.Context(), releaseStep{CLI: hardwareTerraform, Step: stepName})
			if !errors.Is(err, errHardwareStorageUnavailable) {
				_, markerErr := os.Stat(makeMarker)
				t.Fatalf("%s returned %v and invoked make = %t, want the typed storage wait before make", stepName, err, markerErr == nil)
			}
			if _, err := os.Stat(makeMarker); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("%s invoked make despite unavailable storage", stepName)
			}
		})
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

func TestReleaseUpgradeRunsTheFullSuiteWithAReleaseDeadline(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(context.Context, *hardwareReleaseDriver) error
	}{
		{"hardware", func(ctx context.Context, driver *hardwareReleaseDriver) error {
			return driver.run(ctx, releaseStep{CLI: hardwareTerraform, Step: stepUpgrade})
		}},
		{"kind", func(ctx context.Context, driver *hardwareReleaseDriver) error {
			_, err := runKindReleaseStep(ctx, driver, "localhost", releaseStep{CLI: hardwareTerraform, Step: stepUpgrade})
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			directory := t.TempDir()
			record := filepath.Join(directory, "make-args")
			makeScript := "#!/bin/sh\n" +
				"printf '%s\\n' \"$@\" > \"$RECORD_ARGS\"\n" +
				"printf '%s\\n' '    --- PASS: TestAccPipeline_UpgradeFromPreviousRelease/walkthrough/cluster (1.2s)'\n"
			if err := os.WriteFile(filepath.Join(directory, "make"), []byte(makeScript), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", directory)
			var report bytes.Buffer
			driver := &hardwareReleaseDriver{
				do:        env{"PATH": directory, "RECORD_ARGS": record, "REAL_API_CONFIRM": "hardware.invalid", "DIRS": "cluster"},
				directory: directory, cliDir: directory, report: &report,
			}
			if err := tc.run(t.Context(), driver); err != nil {
				t.Fatal(err)
			}
			args := strings.Fields(strings.ReplaceAll(string(readFile(t, record)), "\n", " "))
			raw := string(readFile(t, record))
			if !strings.Contains(raw, "TESTACC_FLAGS=-count=1 -timeout 24h -parallel 8 -v\n") {
				t.Errorf("make arguments lack the release timeout and verbose flags: %q", args)
			}
			if !strings.Contains(raw, "DIRS=\n") || strings.Contains(raw, "DIRS=cluster\n") {
				t.Errorf("make arguments did not explicitly clear DIRS: %q", args)
			}
		})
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
		{"smoke", "    --- PASS: TestAccCluster_AbsoluteClusterTypeCreates/cluster (1.2s)\n", true},
		{"smoke", "    --- PASS: TestAccAnAbsoluteClusterTypeCreates/cluster (1.2s)\n", false},
		{"smoke", "--- PASS: TestAccCluster_AbsoluteClusterTypeCreates/instance_group (1.2s)\n", false},
		{"upgrade", "    --- PASS: TestAccPipeline_UpgradeFromPreviousRelease/walkthrough/cluster (1.2s)\n", true},
		{"upgrade", "coverage not checked: DIRS runs only some directories\n    --- PASS: TestAccPipeline_UpgradeFromPreviousRelease/walkthrough/cluster (1.2s)\n", false},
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
