package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

const (
	loopbackHostname          = "localhost"
	kindFixtureCleanupTimeout = 5 * time.Minute
)

func startKindRelease(ctx context.Context, e env, report io.Writer) error {
	endpoint, err := url.Parse(e["K0RDENT_ENDPOINT"])
	if err != nil || endpoint == nil || !kindReleaseEndpoint(endpoint) {
		return errors.New("release-candidate kind checks require a loopback API endpoint")
	}
	if !strings.HasPrefix(e["REAL_API_KUBE_CONTEXT"], "kind-") {
		return errors.New("set REAL_API_KUBE_CONTEXT to the local kind context")
	}
	if e["ACC_REAL_CLUSTER_TYPE"] == "" || e["ACC_REAL_WORKER_POOL"] == "" {
		return errors.New("set ACC_REAL_CLUSTER_TYPE and ACC_REAL_WORKER_POOL for the kind pipeline")
	}
	if strings.Contains(" "+e["REAL_API_WALKTHROUGH_GAPS"]+" ", " no-file-store ") {
		return errors.New("seed the file-store catalog with make test-kind-stack before the release-candidate checks")
	}
	if scopeErr := requirePipelineScopeProject(e); scopeErr != nil {
		return scopeErr
	}
	directory, cliDir, commit, err := releaseRunInputs(e, "kind")
	if err != nil {
		return err
	}
	clis, err := requiredReleaseCLIs(".github/workflows/ci.yml")
	if err != nil {
		return err
	}
	releaseLock, err := lockHardwareDirectory(directory)
	if err != nil {
		return err
	}
	defer releaseLock.Close()
	if proofErr := requireUnusedProof(directory, "kind.json"); proofErr != nil {
		return proofErr
	}
	driver := hardwareReleaseDriver{do: e, directory: directory, cliDir: cliDir, report: report}
	driver.pipeline, err = releasePipelineCases()
	if err != nil {
		return err
	}
	if err := driver.confirmCLIs(ctx, clis); err != nil {
		return err
	}
	steps := kindReleaseSteps(clis)
	receipt := releaseReceipt{Version: 1, Environment: "kind", Commit: commit}
	for _, step := range steps {
		waits, err := runKindReleaseStep(ctx, &driver, endpoint.Host, step)
		if err != nil {
			return fmt.Errorf("kind %s %s: %w", step.CLI, step.Step, err)
		}
		row := releaseProofRow{releaseStep: step, Status: proofPassed}
		if waits {
			row.WaitingForPlatform = mixedPoolPlatformAsk
			row.Reason = "The guard refused before a cluster write. The separate kind probe reproduced the platform's INTERNAL failure."
		}
		receipt.Steps = append(receipt.Steps, row)
	}
	return writeHardwareJSON(filepath.Join(directory, "kind.json"), receipt)
}

func kindReleaseEndpoint(endpoint *url.URL) bool {
	if endpoint.User != nil || endpoint.RawQuery != "" || endpoint.ForceQuery || endpoint.Fragment != "" ||
		(endpoint.Scheme != "http" && endpoint.Scheme != httpsScheme) {
		return false
	}
	host := endpoint.Hostname()
	return strings.EqualFold(host, loopbackHostname) || net.ParseIP(host).IsLoopback()
}

func runKindReleaseStep(ctx context.Context, driver *hardwareReleaseDriver, host string, step releaseStep) (bool, error) {
	var args []string
	binary := driver.binary(step.CLI)
	switch step.Step {
	case "verify":
		args = []string{"test-kind-verify", "real-api-record-release-check"}
	case stepUpgrade:
		args = []string{"test-kind-upgrade", "UPGRADE_CLIS=" + binary, "UPGRADE_KEEP=1"}
	case stepPipeline:
		return runKindPipeline(ctx, driver, host, step, binary)
	default:
		return false, fmt.Errorf("unexpected kind stage %q", step.Step)
	}
	return false, driver.runMake(ctx, step, append(args, "TF_BIN="+binary), nil)
}

func runKindPipeline(ctx context.Context, driver *hardwareReleaseDriver, host string, step releaseStep, binary string) (bool, error) {
	var ordinary, reserved []string
	for _, name := range driver.pipeline {
		if kindNeedsReservations(name) {
			reserved = append(reserved, name)
		} else {
			ordinary = append(ordinary, name)
		}
	}
	common := []string{"ACC_REAL_CONFIRM=" + host, "TF_BIN=" + binary}
	normalArgs := append([]string{"test-kind-pipeline", pipelineAcceptanceSelector(ordinary)}, common...)
	if err := driver.runMake(ctx, step, normalArgs, ordinary); err != nil {
		return false, err
	}
	return runKindPipelineReservations(ctx, driver, step, binary, reserved)
}

func runKindPipelineReservations(ctx context.Context, driver *hardwareReleaseDriver, step releaseStep, binary string, required []string) (_ bool, err error) {
	directory, err := os.MkdirTemp(driver.directory, hardwareLogPrefix(step)+"-reservations-*")
	if err != nil {
		return false, err
	}
	file, err := os.Create(filepath.Join(directory, "pipeline.log"))
	if err != nil {
		return false, err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	fmt.Fprintf(driver.report, "kind pipeline with reservations on %s. Log %s\n", step.CLI, file.Name())
	args := []string{"run", filepath.Join(directory, "manifest.json"), binary}
	if err := runKindPipelineFixtureCommand(ctx, args, driver.do, file); err != nil {
		return false, err
	}
	if err := verifyReleaseTestFile(step.Step, file, required); err != nil {
		return false, err
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return false, err
	}
	return kindEmptyPoolEvidence(file)
}

func kindEmptyPoolEvidence(log io.Reader) (bool, error) {
	const versionLine = "the stack runs API "
	var version string
	var guardPassed, probeFailed bool
	scan := bufio.NewScanner(log)
	for scan.Scan() {
		line := scan.Text()
		if _, value, ok := strings.Cut(line, versionLine); ok {
			version = strings.TrimSpace(value)
		}
		guardPassed = guardPassed || strings.Contains(line, "warned and refused before any cluster write")
		probeFailed = probeFailed || strings.Contains(line, "expected platform failure waiting on item 22:")
	}
	if err := scan.Err(); err != nil {
		return false, err
	}
	if version == "" {
		return false, errors.New("reserved kind pipeline did not record the API version")
	}
	affected := provider.EmptyPoolScaleAffected(version)
	if guardPassed != affected || probeFailed != affected {
		return false, errors.New("reserved kind pipeline evidence does not match the deployed API's empty-pool behavior")
	}
	return affected, nil
}

func kindNeedsReservations(name string) bool {
	test, _, _ := strings.Cut(name, "/")
	return test == pipelineFailedCreate || test == "TestAccPipeline_ScalesAnEmptyPoolUpAndBackToZero"
}

func pipelineAcceptanceSelector(cases []string) string {
	names := make([]string, 0, len(cases))
	for _, name := range cases {
		test, _, _ := strings.Cut(name, "/")
		names = append(names, test)
	}
	slices.Sort(names)
	return "RUN=^(" + strings.Join(slices.Compact(names), "|") + ")$$"
}

func releaseRunInputs(e env, environment string) (dir, cliDir, commit string, err error) {
	if e["RELEASE_PROOF_DIR"] == "" || e["RELEASE_CLI_DIR"] == "" {
		return "", "", "", errors.New("set RELEASE_PROOF_DIR and RELEASE_CLI_DIR for the release verification")
	}
	cliDir, err = filepath.Abs(e["RELEASE_CLI_DIR"])
	if err != nil {
		return "", "", "", err
	}
	dir, err = filepath.Abs(e["RELEASE_PROOF_DIR"])
	if err != nil {
		return "", "", "", err
	}
	if directoryErr := os.MkdirAll(dir, 0o700); directoryErr != nil {
		return "", "", "", directoryErr
	}
	commit, err = hardwareGit("rev-parse", "HEAD")
	if err != nil {
		return "", "", "", err
	}
	if !proofCommit.MatchString(commit) {
		return "", "", "", errors.New("could not read the full checked-out commit")
	}
	skip := ":(exclude)ci/real-api/record.json"
	if environment == proofHardware {
		skip = ":(exclude)ci/real-api/hardware-record.json"
	}
	dirty, err := hardwareGit("status", "--porcelain", "--untracked-files=normal", "--", ".", skip)
	if err != nil {
		return "", "", "", err
	}
	if dirty != "" {
		return "", "", "", errors.New("release checks need a clean source checkout")
	}
	return dir, cliDir, commit, nil
}

func runKindPipelineFixtureCommand(ctx context.Context, args []string, e env, out io.Writer) (err error) {
	dir, err := os.MkdirTemp("", "release-kind-fixture-*")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(dir)) }()
	binary := filepath.Join(dir, "kind-fixture.test")
	build := exec.CommandContext(ctx, "go", "test", "-c", "-o", binary, "./internal/tools/release")
	build.Env = e.list()
	build.Stdout, build.Stderr = out, out
	if err := build.Run(); err != nil {
		return fmt.Errorf("build the local kind fixture: %w", err)
	}
	testArgs := []string{"-test.run", "^TestRunLocalKindFixture$", "-test.v", "-test.timeout=60m", "-local-kind-fixture", "--"}
	run := exec.Command(binary, append(testArgs, args...)...)
	run.Env = e.list()
	run.Stdout, run.Stderr = out, out
	return runHardwareProcess(ctx, run, hardwareInterruptGrace+kindFixtureCleanupTimeout)
}
