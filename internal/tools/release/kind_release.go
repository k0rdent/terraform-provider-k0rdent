package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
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

	"github.com/k0rdent/terraform-provider-k0rdent/internal/execpath"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

const (
	loopbackHostname          = "localhost"
	kindFixtureCleanupTimeout = 5 * time.Minute
	kindFixtureRun            = "run"
	kindFixtureKilledUpdate   = "killed-update"
	pipelineKilledUpdate      = testmatrix.PipelineKilledUpdateTest
)

func startKindRelease(ctx context.Context, e env, report io.Writer) error {
	host, err := kindReleasePreflight(e)
	if err != nil {
		return err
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
	if scopeErr := driver.prepareScopeProject(ctx, true); scopeErr != nil {
		return scopeErr
	}
	driver.pipeline, err = releasePipelineCases()
	if err != nil {
		return err
	}
	if cliErr := driver.confirmCLIs(ctx, clis); cliErr != nil {
		return cliErr
	}
	if versionErr := driver.readAPIVersion(ctx); versionErr != nil {
		return versionErr
	}
	steps := kindRunSteps(clis)
	receipt, err := newReleaseReceipt(e, "kind", tree)
	if err != nil {
		return err
	}
	if err := runKindReleaseSteps(ctx, &driver, host, steps, &receipt); err != nil {
		return err
	}
	if err := driver.checkAPIVersion(ctx); err != nil {
		return err
	}
	receipt.APIVersion = driver.progress.Receipt.APIVersion
	return writeReleaseReceipt(directory, receipt)
}

func kindReleasePreflight(e env) (string, error) {
	endpoint, err := url.Parse(e["K0RDENT_ENDPOINT"])
	if err != nil || !kindGatewayEndpoint(endpoint) {
		return "", errors.New("release-candidate kind checks require a loopback API endpoint")
	}
	if !strings.HasPrefix(e["REAL_API_KUBE_CONTEXT"], "kind-") {
		return "", errors.New("set REAL_API_KUBE_CONTEXT to the local kind context")
	}
	if e["ACC_REAL_CLUSTER_TYPE"] == "" || e["ACC_REAL_WORKER_POOL"] == "" {
		return "", errors.New("set ACC_REAL_CLUSTER_TYPE and ACC_REAL_WORKER_POOL for the kind pipeline")
	}
	if strings.Contains(" "+e["REAL_API_WALKTHROUGH_GAPS"]+" ", " no-file-store ") {
		return "", errors.New("seed the file-store catalog with make test-kind-stack before the release-candidate checks")
	}
	return endpoint.Host, nil
}

func runKindReleaseSteps(ctx context.Context, driver *hardwareReleaseDriver, host string, steps []releaseStep, receipt *releaseReceipt) error {
	for _, step := range steps {
		waits, err := runKindReleaseStep(ctx, driver, host, step)
		if err != nil {
			return fmt.Errorf("kind %s %s: %w", step.CLI, step.Step, err)
		}
		row := releaseProofRow{releaseStep: step, Status: proofPassed}
		if waits {
			row.WaitingForPlatform = mixedPoolPlatformAsk
			row.Reason = "The guard refused before a cluster write. The separate kind probe reproduced the platform's INTERNAL failure."
		}
		receipt.Steps = append(receipt.Steps, row)
		// A passed pipeline has checked every case in its logs.
		if step.Step == stepPipeline {
			for _, check := range provenSecondProjectChecks(driver.pipeline) {
				receipt.SecondProject = append(receipt.SecondProject, releaseStep{step.CLI, check})
			}
			for _, failedCreate := range kindFailedCreateSteps(step.CLI) {
				receipt.Steps = append(receipt.Steps, releaseProofRow{releaseStep: failedCreate, Status: proofPassed})
			}
		}
	}
	return nil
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

const terraformBinaryArgument = "TF_BIN="

func runKindReleaseStep(ctx context.Context, driver *hardwareReleaseDriver, host string, step releaseStep) (bool, error) {
	var args []string
	binary := driver.binary(step.CLI)
	switch step.Step {
	case "verify":
		return false, runKindVerify(ctx, driver, step, binary)
	case stepUpgrade:
		args = []string{targetUpgradeKind, "UPGRADE_CLIS=" + binary, "UPGRADE_KEEP=1", releaseUpgradeRun, "DIRS=", "UPGRADE_EXCEPT=", releaseUpgradeTestFlags}
	case stepPipeline:
		return runKindPipeline(ctx, driver, host, step, binary)
	default:
		return false, fmt.Errorf("unexpected kind stage %q", step.Step)
	}
	return false, driver.runMake(ctx, step, append(args, terraformBinaryArgument+binary), nil)
}

func runKindVerify(ctx context.Context, driver *hardwareReleaseDriver, step releaseStep, binary string) error {
	const recordPath = "ci/real-api/record.json"
	previous, err := os.ReadFile(recordPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	started := time.Now().Truncate(time.Second)
	if _, err = runKindReservations(ctx, driver, step, binary, kindFixtureWalkthrough, nil); err != nil {
		return err
	}
	current, err := os.ReadFile(recordPath)
	if err != nil {
		return err
	}
	var record realapi.Record
	if err = json.Unmarshal(current, &record); err != nil {
		return fmt.Errorf("read the kind walkthrough record: %w", err)
	}
	ran, err := time.Parse(time.RFC3339, record.Ran)
	if bytes.Equal(previous, current) || err != nil || ran.Before(started) || ran.After(time.Now()) {
		return errors.New("the kind walkthrough did not write a fresh real-api record")
	}
	if want := releaseCLIVersionLine(step.CLI); record.Terraform != want {
		return fmt.Errorf("kind walkthrough recorded CLI %q, want %q", record.Terraform, want)
	}
	if err = driver.runMake(ctx, step, []string{"real-api-record-kind-release-check", terraformBinaryArgument + binary}, nil); err != nil {
		return err
	}
	checked, err := os.ReadFile(recordPath)
	if err != nil {
		return err
	}
	if !bytes.Equal(current, checked) {
		return errors.New("the kind walkthrough record changed during the release check")
	}
	return nil
}

func runKindPipeline(ctx context.Context, driver *hardwareReleaseDriver, host string, step releaseStep, binary string) (bool, error) {
	cases := make(map[string][]string)
	for _, name := range driver.pipeline {
		mode := kindPipelineFixtureMode(name)
		cases[mode] = append(cases[mode], name)
	}
	if err := runKindOrdinaryPipeline(ctx, driver, host, step, binary, cases[""]); err != nil {
		return false, err
	}
	if _, err := runKindReservations(ctx, driver, step, binary, kindFixtureKilledUpdate, cases[kindFixtureKilledUpdate]); err != nil {
		return false, err
	}
	return runKindReservations(ctx, driver, step, binary, kindFixtureRun, cases[kindFixtureRun])
}

func runKindOrdinaryPipeline(ctx context.Context, driver *hardwareReleaseDriver, host string, step releaseStep, binary string, cases []string) error {
	args := []string{targetPipelineKind, pipelineAcceptanceSelector(cases), "ACC_REAL_CONFIRM=" + host, terraformBinaryArgument + binary}
	return driver.withScopeProject(ctx, step, cases, true, func(d *hardwareReleaseDriver) error {
		return d.runMake(ctx, step, args, cases)
	})
}

func runKindReservations(ctx context.Context, driver *hardwareReleaseDriver, step releaseStep, binary, mode string, required []string) (_ bool, err error) {
	directory, err := os.MkdirTemp(driver.directory, hardwareLogPrefix(step)+"-reservations-*")
	if err != nil {
		return false, err
	}
	stage := step.Step
	if mode != kindFixtureRun {
		stage = mode
	}
	logName := stage + ".log"
	logs, err := os.OpenRoot(directory)
	if err != nil {
		return false, releaseOpenError(directory, logName, err)
	}
	defer logs.Close()
	file, err := logs.OpenFile(logName, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return false, releaseOpenError(directory, logName, err)
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	fmt.Fprintf(driver.report, "kind %s with reservations on %s. Log %s\n", stage, step.CLI, file.Name())
	args := []string{mode, filepath.Join(directory, "manifest.json"), binary}
	if err := runKindPipelineFixtureCommand(ctx, args, driver.do, file); err != nil {
		return false, err
	}
	if mode == kindFixtureWalkthrough {
		return false, nil
	}
	if err := driver.verifyReleaseTestFile(step.Step, file, required); err != nil {
		return false, err
	}
	if mode != kindFixtureRun {
		return false, nil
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

func kindPipelineFixtureMode(name string) string {
	test, _, _ := strings.Cut(name, "/")
	switch test {
	case pipelineKilledUpdate, testmatrix.PipelineKilledScaleTest:
		return kindFixtureKilledUpdate
	case pipelineFailedCreate, testmatrix.PipelineScaleFromZeroTest:
		return kindFixtureRun
	default:
		return ""
	}
}

func pipelineAcceptanceSelector(cases []string) string {
	names := make([]string, 0, len(cases))
	for _, name := range cases {
		test, _, _ := strings.Cut(name, "/")
		names = append(names, test)
	}
	slices.Sort(names)
	return "RUN=^(" + strings.Join(slices.Compact(names), "|") + `)\z`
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
	dirty, err := hardwareGit(exec.Command("git", "status", "--porcelain", "--untracked-files=normal", "--", ".", skip))
	if err != nil {
		return "", "", "", err
	}
	if dirty != "" {
		return "", "", "", errors.New("release checks need a clean source checkout")
	}
	return dir, cliDir, tree, nil
}

func validateReleaseProofDirectory(dir string) error {
	root, err := hardwareGit(exec.Command("git", "rev-parse", "--show-toplevel"))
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
	// #nosec G204 -- hardwareGit pins the selected Git path to an absolute regular file and checks the operation. The proof-directory path is a literal pathspec after --.
	tracked, err := hardwareGit(exec.Command("git", "ls-files", "--", ":(literal)"+filepath.ToSlash(relative)))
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
	// #nosec G204 -- hardwareGit pins the selected Git path to an absolute regular file and checks the operation. The proof-directory path is one operand after --.
	ignored, ignoreErr := hardwareGit(exec.Command("git", "check-ignore", "--", ignorePath))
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
	buildArgs, err := (execpath.GoBuild{Output: binary, Package: "./internal/tools/release", TestBinary: true}).Args()
	if err != nil {
		return fmt.Errorf("build the local kind fixture: %w", err)
	}
	// #nosec G204 -- GoBuild.Args checks the fixed kind test package and yields an absolute private build output. Pin checks the selected Go path is an absolute regular file.
	build := exec.CommandContext(ctx, "go", buildArgs...)
	if err := execpath.Pin(build); err != nil {
		return fmt.Errorf("build the local kind fixture: %w", err)
	}
	build.Env = e.List()
	build.Stdout, build.Stderr = out, out
	if buildErr := build.Run(); buildErr != nil {
		return fmt.Errorf("build the local kind fixture: %w", buildErr)
	}
	if err := execpath.CheckBuilt(binary); err != nil {
		return fmt.Errorf("locate the built kind fixture: %w", err)
	}
	runArgs := append([]string{"-test.run", "^TestRunLocalKindFixture$", "-test.v", "-test.timeout=60m", "-local-kind-fixture", "--"}, args...)
	// #nosec G204 -- This function builds the kind test binary and CheckBuilt checks its absolute path and mode. The test selector is fixed and fixture operands follow --.
	run := exec.CommandContext(context.Background(), binary, runArgs...)
	run.Env = e.List()
	run.Stdout, run.Stderr = out, out
	return runHardwareProcess(ctx, run, hardwareInterruptGrace+kindFixtureCleanupTimeout)
}
