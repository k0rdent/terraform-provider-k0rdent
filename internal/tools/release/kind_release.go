package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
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
	if err != nil || !kindGatewayEndpoint(endpoint) {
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
	directory, cliDir, tree, err := releaseRunInputs(e, "kind")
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
	receipt := releaseReceipt{Version: treeReceiptVersion, Environment: "kind", Tree: tree}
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

func kindGatewayEndpoint(endpoint *url.URL) bool {
	if !kindFixtureLoopback(endpoint) || endpoint.User != nil || endpoint.Path != "" || endpoint.RawQuery != "" ||
		endpoint.ForceQuery || endpoint.Fragment != "" {
		return false
	}
	port, err := strconv.Atoi(endpoint.Port())
	return err == nil && port >= 8000 && port <= 65345
}

func kindFixtureLoopback(u *url.URL) bool {
	return u != nil && u.Scheme == "http" && kindFixtureLocalHost(u.Hostname())
}

func kindFixtureLocalHost(host string) bool {
	return host == loopbackHostname || host == "127.0.0.1" || host == "::1"
}

func runKindReleaseStep(ctx context.Context, driver *hardwareReleaseDriver, host string, step releaseStep) (bool, error) {
	var args []string
	binary := driver.binary(step.CLI)
	switch step.Step {
	case "verify":
		args = []string{"test-kind-verify", "real-api-record-release-check"}
	case stepUpgrade:
		args = []string{"test-kind-upgrade", "UPGRADE_CLIS=" + binary, "UPGRADE_KEEP=1", "DIRS=", releaseUpgradeTestFlags}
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
	scan.Buffer(make([]byte, 64<<10), 4<<20)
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

func releaseRunInputs(e env, environment string) (dir, cliDir, tree string, err error) {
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
	if validationErr := validateReleaseProofDirectory(dir); validationErr != nil {
		return "", "", "", validationErr
	}
	if directoryErr := os.MkdirAll(dir, 0o700); directoryErr != nil {
		return "", "", "", directoryErr
	}
	tree, err = releaseTree("", "HEAD")
	if err != nil {
		return "", "", "", err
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
	return dir, cliDir, tree, nil
}

func validateReleaseProofDirectory(dir string) error {
	root, err := hardwareGit("rev-parse", "--show-toplevel")
	if err != nil {
		return err
	}
	root, err = releaseCanonicalPath(root)
	if err != nil {
		return err
	}
	dir, err = releaseCanonicalPath(dir)
	if err != nil {
		return err
	}
	relative, err := releaseProofRelativePath(root, dir)
	if err != nil || relative == "" {
		return err
	}
	relative, err = proofPathSpelling(root, relative)
	if err != nil {
		return err
	}
	invalid := errors.New("RELEASE_PROOF_DIR inside the source checkout must be Git-ignored and contain no tracked files. Use a Git-ignored proof directory or a path outside the checkout")
	tracked, err := hardwareGit("ls-files", "--", ":(literal)"+filepath.ToSlash(relative))
	if err != nil {
		return err
	}
	if tracked != "" {
		return invalid
	}
	ignorePath := relative
	if ignorePath != "." {
		ignorePath += string(filepath.Separator)
	}
	ignored, ignoreErr := hardwareGit("check-ignore", "--", ignorePath)
	if ignoreErr != nil || ignored == "" {
		return invalid
	}
	return nil
}

func proofPathSpelling(root, relative string) (string, error) {
	if relative == "." {
		return relative, nil
	}
	parts := strings.Split(relative, string(filepath.Separator))
	parent := root
	for i, part := range parts {
		info, err := os.Stat(filepath.Join(parent, part))
		if errors.Is(err, os.ErrNotExist) {
			break
		}
		if err != nil {
			return "", err
		}
		entries, err := os.ReadDir(parent)
		if err != nil {
			return "", err
		}
		for _, entry := range entries {
			if strings.EqualFold(entry.Name(), part) {
				onDisk, infoErr := entry.Info()
				if infoErr == nil && os.SameFile(onDisk, info) {
					parts[i] = entry.Name()
					break
				}
			}
		}
		parent = filepath.Join(parent, parts[i])
	}
	return filepath.Join(parts...), nil
}

func releaseProofRelativePath(root, dir string) (string, error) {
	rootInfo, err := os.Stat(root)
	if err != nil {
		return "", err
	}
	relative := "."
	for {
		info, err := os.Stat(dir)
		if err == nil && os.SameFile(rootInfo, info) {
			return relative, nil
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", nil
		}
		relative = filepath.Join(filepath.Base(dir), relative)
		dir = parent
	}
}

func releaseCanonicalPath(path string) (string, error) {
	var suffix string
	for {
		resolved, err := filepath.EvalSymlinks(path)
		if err == nil {
			return filepath.Join(resolved, suffix), nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(path)
		if parent == path {
			return "", err
		}
		suffix = filepath.Join(filepath.Base(path), suffix)
		path = parent
	}
}

func runKindPipelineFixtureCommand(ctx context.Context, args []string, e env, out io.Writer) (err error) {
	dir, err := os.MkdirTemp("", "release-kind-fixture-*")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(dir)) }()
	binary := filepath.Join(dir, "kind-fixture.test")
	build := exec.CommandContext(ctx, "go", "test", "-c", "-o", binary, "./internal/tools/release")
	build.Env = e.List()
	build.Stdout, build.Stderr = out, out
	if err := build.Run(); err != nil {
		return fmt.Errorf("build the local kind fixture: %w", err)
	}
	testArgs := []string{"-test.run", "^TestRunLocalKindFixture$", "-test.v", "-test.timeout=60m", "-local-kind-fixture", "--"}
	run := exec.Command(binary, append(testArgs, args...)...)
	run.Env = e.List()
	run.Stdout, run.Stderr = out, out
	return runHardwareProcess(ctx, run, hardwareInterruptGrace+kindFixtureCleanupTimeout)
}
