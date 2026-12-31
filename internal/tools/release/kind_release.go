package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/execpath"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

const (
	loopbackHostname          = "localhost"
	kindFixtureCleanupTimeout = 5 * time.Minute
	// kindFixtureRun runs the three modes after it with one fixture, for a run
	// by hand.
	kindFixtureRun          = "run"
	kindFixtureAdopt        = "failed-create-adopt"
	kindFixtureReplace      = "failed-create-replace"
	kindFixtureScale        = "scale-from-zero"
	kindFixtureKilledUpdate = "killed-update"
	pipelineKilledUpdate    = testmatrix.PipelineKilledUpdateTest
)

func startKindRelease(ctx context.Context, e env, report io.Writer) error {
	if strings.TrimSpace(e[kindReleaseStacks]) != "" {
		return startKindParts(ctx, e, report)
	}
	return runKindHere(ctx, e, report, nil)
}

// kindRun is what a kind release run reads before it starts. Closing it frees
// the proof directory.
type kindRun struct {
	directory, cliDir, tree string
	clis                    []string
	lock                    *hardwareLock
}

func openKindRun(e env) (run kindRun, err error) {
	if run.directory, run.cliDir, run.tree, err = releaseRunInputs(e, "kind"); err != nil {
		return run, err
	}
	if run.clis, err = requiredReleaseCLIs(".github/workflows/ci.yml"); err != nil {
		return run, err
	}
	if run.lock, err = lockHardwareDirectory(run.directory); err != nil {
		return run, err
	}
	if err = requireUnusedProof(run.directory, "kind.json"); err != nil {
		return run, errors.Join(err, run.lock.Close())
	}
	return run, nil
}

// runKindHere runs the checks against the stack in e, one after another. With
// only set, it runs that part alone and writes the part's receipt.
func runKindHere(ctx context.Context, e env, report io.Writer, only *releaseStep) error {
	delete(e, realapi.StackShared)
	host, err := kindReleasePreflight(e)
	if err != nil {
		return err
	}
	run, err := openKindRun(e)
	if err != nil {
		return err
	}
	defer run.lock.Close()
	clis, parts, err := selectKindParts(run.clis, only)
	if err != nil {
		return err
	}
	driver := hardwareReleaseDriver{do: e, directory: run.directory, cliDir: run.cliDir, report: report}
	if err = driver.prepareKind(ctx, clis, parts); err != nil {
		return err
	}
	receipt, err := driver.startKindReceipt(run.tree)
	if err != nil {
		return err
	}
	if versionErr := driver.readAPIVersion(ctx); versionErr != nil {
		return versionErr
	}
	receipt.APIVersion = driver.progress.Receipt.APIVersion
	passed, err := runKindPartsInOrder(ctx, &driver, host, parts, &receipt)
	if err != nil {
		return err
	}
	if err := driver.checkAPIVersion(ctx); err != nil {
		return err
	}
	if only != nil {
		return writeKindPart(run.directory, passed[0])
	}
	if err := receipt.addKindParts(clis, driver.pipeline, passed); err != nil {
		return err
	}
	return writeReleaseReceipt(run.directory, receipt)
}

// selectKindParts returns every part, or only the one asked for.
func selectKindParts(clis []string, only *releaseStep) ([]string, []releaseStep, error) {
	parts := kindParts(clis)
	if only == nil {
		return clis, parts, nil
	}
	if !slices.Contains(parts, *only) {
		return nil, nil, fmt.Errorf("the kind release has no part %s on %s", only.Step, only.CLI)
	}
	return []string{only.CLI}, []releaseStep{*only}, nil
}

// prepareKind checks what the parts need before the first one starts.
func (d *hardwareReleaseDriver) prepareKind(ctx context.Context, clis []string, parts []releaseStep) (err error) {
	if slices.ContainsFunc(parts, func(part releaseStep) bool { return part.Step == stepPipeline }) {
		if err = d.prepareScopeProject(ctx, true); err != nil {
			return err
		}
	}
	if d.pipeline, err = releasePipelineCases(); err != nil {
		return err
	}
	if err = d.shareKindClients(clis); err != nil {
		return err
	}
	return d.confirmCLIs(ctx, clis)
}

// startKindReceipt begins the receipt of the tree that the run started on.
// checkSource then holds every step to that tree.
func (d *hardwareReleaseDriver) startKindReceipt(tree string) (releaseReceipt, error) {
	receipt, err := newReleaseReceipt(d.do, "kind", tree)
	if err != nil {
		return receipt, err
	}
	d.progress.Head, err = checkoutHead()
	d.progress.Receipt = receipt
	return receipt, err
}

func runKindPartsInOrder(ctx context.Context, driver *hardwareReleaseDriver, host string, parts []releaseStep, receipt *releaseReceipt) ([]kindPartReceipt, error) {
	var passed []kindPartReceipt
	for _, part := range parts {
		err := runKindPart(ctx, driver, host, part)
		if err == nil {
			err = driver.checkSource() // the reservation fixture doesn't run Make
		}
		if err != nil {
			return nil, fmt.Errorf("kind %s %s: %w", part.CLI, part.Step, err)
		}
		passed = append(passed, receipt.kindPart(part))
	}
	return passed, nil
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

const (
	kindAdoptCase   = "adopt-destroy"
	kindReplaceCase = "replace-destroy"
	// kindFixtureSlot keeps the servers of fixtures that run at once apart.
	kindFixtureSlot  = "KIND_FIXTURE_SLOT"
	kindFixtureSlots = 5
)

const terraformBinaryArgument = "TF_BIN="

func runKindPart(ctx context.Context, driver *hardwareReleaseDriver, host string, part releaseStep) error {
	binary := driver.binary(part.CLI)
	switch part.Step {
	case kindPartVerify:
		return runKindVerify(ctx, driver, part, binary)
	case stepUpgrade:
		return driver.runMake(ctx, part, []string{targetUpgradeKind, "UPGRADE_CLIS=" + binary, "UPGRADE_KEEP=1", releaseUpgradeRun, "DIRS=", "UPGRADE_EXCEPT=",
			releaseUpgradeTestFlags, terraformBinaryArgument + binary}, nil)
	case stepPipeline:
		return runKindPipeline(ctx, driver, host, part, binary)
	default:
		return fmt.Errorf("unexpected kind stage %q", part.Step)
	}
}

func runKindVerify(ctx context.Context, driver *hardwareReleaseDriver, step releaseStep, binary string) error {
	const recordPath = "ci/real-api/record.json"
	previous, err := os.ReadFile(recordPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	started := time.Now().Truncate(time.Second)
	if err = runKindReservations(ctx, driver, step, binary, kindFixtureWalkthrough, nil); err != nil {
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

// runKindPipeline runs the two tests that pause the API worker first because
// they stop work across the stack. The remaining groups can run concurrently
// with separate project clients. Each fixture has its own servers and
// ClusterType. The runner checks for leftover resources before and after the
// remaining groups.
func runKindPipeline(ctx context.Context, driver *hardwareReleaseDriver, host string, step releaseStep, binary string) error {
	pausing, together := splitWorkerPauses(kindPipelineCases(driver.pipeline, ""))
	if err := runKindOrdinaryPipeline(ctx, driver, host, step, binary, pausing); err != nil {
		return err
	}
	if err := driver.checkKindStack(ctx, step); err != nil {
		return err
	}
	shared := *driver
	shared.do, shared.report = maps.Clone(driver.do), &lockedWriter{w: driver.report}
	shared.do[realapi.StackShared] = "1"
	groups := []func(context.Context) error{func(ctx context.Context) error {
		return runKindOrdinaryPipeline(ctx, &shared, host, step, binary, together)
	}}
	for i, mode := range kindPipelineFixtures {
		own := shared
		own.do = maps.Clone(shared.do)
		own.do[kindFixtureSlot] = strconv.Itoa(i)
		groups = append(groups, func(ctx context.Context) error {
			return runKindReservations(ctx, &own, step, binary, mode, kindPipelineCases(own.pipeline, mode))
		})
	}
	// With one account, tests that run at once only queue for its tokens, and
	// the queue can outlast their timeouts.
	atOnce := len(groups)
	if driver.do[kindProjectClients] == "" {
		atOnce = 1
	}
	if err := runKindGroups(ctx, atOnce, groups); err != nil {
		return err
	}
	return driver.checkKindStack(ctx, step)
}

// runKindGroups runs up to atOnce groups at a time. The first failure stops the
// others, and those that haven't started don't.
func runKindGroups(ctx context.Context, atOnce int, groups []func(context.Context) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	failures, slots := make([]error, len(groups)), make(chan struct{}, atOnce)
	var running sync.WaitGroup
	for i, group := range groups {
		slots <- struct{}{}
		running.Go(func() {
			defer func() { <-slots }()
			if failures[i] = ctx.Err(); failures[i] == nil {
				failures[i] = group(ctx)
			}
			if failures[i] != nil {
				cancel()
			}
		})
	}
	running.Wait()
	return errors.Join(failures...)
}

var kindPipelineFixtures = []string{kindFixtureReplace, kindFixtureAdopt, kindFixtureScale, kindFixtureKilledUpdate}

func splitWorkerPauses(cases []string) (pausing, others []string) {
	for _, name := range cases {
		test, _, _ := strings.Cut(name, "/")
		if slices.Contains(testmatrix.WorkerPauseTests(), test) {
			pausing = append(pausing, name)
		} else {
			others = append(others, name)
		}
	}
	return pausing, others
}

// checkKindStack fails if the stack holds anything from an earlier test.
func (d *hardwareReleaseDriver) checkKindStack(ctx context.Context, step releaseStep) error {
	cmd := exec.Command("go", "run", "./internal/tools/realapi", "stack-check")
	if err := execpath.Pin(cmd); err != nil {
		return err
	}
	var out bytes.Buffer
	cmd.Env, cmd.Stdout, cmd.Stderr = d.do.List(), &out, &out
	if err := d.runChild(ctx, cmd, step, "stack-check"); err != nil {
		return fmt.Errorf("the stack isn't empty after a pipeline test: %w\n%s", err, out.String())
	}
	return nil
}

// kindPipelineCases are the pipeline cases that run in one fixture mode. The
// empty mode is the tests that need no reserved servers.
func kindPipelineCases(pipeline []string, mode string) []string {
	return slices.DeleteFunc(slices.Clone(pipeline), func(name string) bool { return kindPipelineFixtureMode(name) != mode })
}

func runKindOrdinaryPipeline(ctx context.Context, driver *hardwareReleaseDriver, host string, step releaseStep, binary string, cases []string) error {
	args := []string{targetPipelineKind, pipelineAcceptanceSelector(cases), "ACC_REAL_CONFIRM=" + host, terraformBinaryArgument + binary}
	return driver.withScopeProject(ctx, step, cases, true, func(d *hardwareReleaseDriver) error {
		if d.do[realapi.StackShared] == "1" {
			args[0] = targetSharedKindPipeline
			d.do["ACC_REAL_TOKEN_SCOPE_USE_ORG"] = "1"
			d.do["ACC_REAL_GAPS"] = d.do["REAL_API_WALKTHROUGH_GAPS"]
		}
		return d.runMake(ctx, step, args, cases)
	})
}

func runKindReservations(ctx context.Context, driver *hardwareReleaseDriver, step releaseStep, binary, mode string, required []string) (err error) {
	directory, err := os.MkdirTemp(driver.directory, hardwareLogPrefix(step)+"-reservations-*")
	if err != nil {
		return err
	}
	stage := step.Step
	if mode != kindFixtureRun {
		stage = mode
	}
	logName := stage + ".log"
	logs, err := os.OpenRoot(directory)
	if err != nil {
		return releaseOpenError(directory, logName, err)
	}
	defer logs.Close()
	file, err := logs.OpenFile(logName, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return releaseOpenError(directory, logName, err)
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	fmt.Fprintf(driver.report, "kind %s with reservations on %s. Log %s\n", stage, step.CLI, file.Name())
	args := []string{mode, filepath.Join(directory, "manifest.json"), binary}
	if err := runKindPipelineFixtureCommand(ctx, args, driver.do, file); err != nil {
		return err
	}
	if mode == kindFixtureWalkthrough {
		return nil
	}
	return driver.verifyReleaseTestFile(step.Step, file, required)
}

func kindPipelineFixtureMode(name string) string {
	test, _, _ := strings.Cut(name, "/")
	switch {
	case test == pipelineKilledUpdate || test == testmatrix.PipelineKilledScaleTest:
		return kindFixtureKilledUpdate
	case test == testmatrix.PipelineScaleFromZeroTest:
		return kindFixtureScale
	case name == pipelineFailedCreate+"/"+kindReplaceCase:
		return kindFixtureReplace
	case test == pipelineFailedCreate:
		return kindFixtureAdopt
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
	dirty, err := changedSource(environment)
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
