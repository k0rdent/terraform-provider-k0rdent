package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/execpath"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/hardwaremint"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/hardwareset"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/poolcapacity"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/cliout"
)

const (
	hardwareProgressFile = "hardware-progress.json"
	hardwareProofFile    = "hardware.json"
)

type hardwareReleaseDriver struct {
	// Copies running in the pool persist child groups through the original driver.
	owner        *hardwareReleaseDriver
	progressMu   *sync.Mutex
	groupGrace   time.Duration
	serverPause  time.Duration // between readings before a retry, or zero for the usual pause
	do           env
	directory    string
	cliDir       string
	progress     hardwareProgress
	report       io.Writer
	steps        []releaseStep
	extra        []releaseStep
	clis         []string
	pipeline     []string
	scopeProject scopeProjectRunner
	caseNote     string
	api          *k0rdent.ClientWithResponses
	catalog      map[string][]k0rdent.ClusterTypeNodePool
	measured     *hardwareCapacity
	shortage     error
	ledger       usageLedger // shared by the required set and the extra one
	legacyScope  string
}

type hardwareProgress struct {
	Head          string            `json:"head,omitempty"`
	SweepRun      string            `json:"sweep_run,omitempty"`
	InFlight      map[string]int    `json:"in_flight,omitempty"`
	InFlightBirth map[string]string `json:"in_flight_birth,omitempty"`
	Scope         string            `json:"scope"`
	Receipt       releaseReceipt    `json:"receipt"`
	// RestRunID belongs to the current passing rest row.
	RestRunID string `json:"rest_run_id,omitempty"`
	// Cases records which cases have passed in each unfinished stage.
	Cases map[string][]string `json:"cases,omitempty"`
}

type hardwareJournalEntry struct {
	Tier               int       `json:"tier"`
	Extra              bool      `json:"extra,omitempty"`
	CLI                string    `json:"cli"`
	Step               string    `json:"step"`
	Status             string    `json:"status"`
	Reason             string    `json:"reason,omitempty"`
	Duration           string    `json:"duration,omitempty"`
	ResultAt           time.Time `json:"result_at"`
	Events             string    `json:"events,omitempty"`
	Decision           string    `json:"decision,omitempty"`
	Failure            string    `json:"failure_source,omitempty"`
	PoolGrowth         string    `json:"pool_growth,omitempty"`
	ClusterTypeUpgrade string    `json:"cluster_type_upgrade,omitempty"`
	// GrowthShown records the worker pool growth scenario reported in the receipt.
	GrowthShown string `json:"growth_shown,omitempty"`
	// ClearedTaint records the receipt's result for the cleared startup taint check.
	ClearedTaint string `json:"cleared_taint,omitempty"`
	FakeDrift    string `json:"fake_drift,omitempty"`
	Waiting      bool   `json:"waiting_for_hardware,omitempty"`
}

func startHardwareRelease(ctx context.Context, e env, report io.Writer) error {
	driver, err := newHardwareReleaseDriver(e, report)
	if err != nil {
		return err
	}
	releaseLock, err := lockHardwareDirectory(driver.directory)
	if err != nil {
		return err
	}
	defer releaseLock.Close()
	driver.do[hardwaremint.FileEnv] = filepath.Join(driver.directory, "hardware-mints")
	driver.do[hardwaremint.HostEnv] = driver.do["REAL_API_CONFIRM"]
	clis, err := requiredReleaseCLIs(".github/workflows/ci.yml")
	if err != nil {
		return err
	}
	if err = driver.chooseSet(clis); err != nil {
		return err
	}
	switch {
	case e[hardwareOverrideFile] != "":
		return driver.finalizeOverride(ctx)
	case e[extraFailureNotes] != "":
		return driver.noteExtraFailures()
	case e[judgeFakeDrift] == "1":
		return driver.judgeFakeDrift(ctx)
	}
	wanted, err := extraTestsWanted(e)
	if err != nil {
		return err
	}
	if err := driver.prepare(ctx, clis); err != nil {
		return err
	}
	return driver.runSets(ctx, wanted)
}

// chooseSet picks the steps this release needs from what it changed.
func (d *hardwareReleaseDriver) chooseSet(clis []string) error {
	chosen := hardwareset.Type(d.do[releaseTypeOption])
	if chosen != "" {
		if _, err := hardwareset.Parse(string(chosen)); err != nil {
			return err
		}
	}
	set, err := planHardwareSet("", "HEAD", releasedVersion("", d.progress.Receipt.Tree, d.do["RELEASE_TAG"]), chosen)
	if err != nil {
		return err
	}
	d.progress.Receipt.Set = &set
	delete(d.do, "PREVIOUS")
	d.clis = clis
	d.steps, d.extra = set.steps(hardwareReleaseSteps(clis), otherSupportedReleases), hardwareExtraSteps(clis)
	fmt.Fprint(d.report, set.report())
	return nil
}

// runSets runs the required set, and then the extra set if it's wanted. With a
// finished required set in the proof directory, only the extra set runs.
func (d *hardwareReleaseDriver) runSets(ctx context.Context, extra bool) error {
	finished := false
	if extra {
		var err error
		if finished, err = d.requiredSetFinished(); err != nil {
			return err
		}
		if finished && d.do["FROM"] != "" {
			return errors.New("FROM selects a required step, and the required set has already passed. Run make test-hardware-release EXTRA_CLI_TESTS=1 FROM= to continue the extra set. Use a new RELEASE_PROOF_DIR for another required run")
		}
	}
	if !finished {
		if err := d.runRequiredSet(ctx); err != nil {
			return err
		}
	}
	if extra {
		return d.runExtraTests(ctx)
	}
	fmt.Fprint(d.report, extraReport(nil, d.extra))
	return d.requireNoHardwareWait()
}

// requireNoHardwareWait fails a completed run if the receipt lists a step
// waiting for hardware without a release override.
func (d *hardwareReleaseDriver) requireNoHardwareWait() error {
	if err := verifyHardwareReceipt(d.progress.Receipt, d.steps, "", "", d.do[acceptWaitingHardware] == "1"); err != nil {
		return fmt.Errorf("the receipt is saved, but not everything ran: %w. %s=1 accepts that", err, acceptWaitingHardware)
	}
	return nil
}

func (d *hardwareReleaseDriver) prepare(ctx context.Context, clis []string) error {
	if err := d.requireQuotaCap(ctx); err != nil {
		return err
	}
	if err := d.prepareScopeProject(ctx, false); err != nil {
		return err
	}
	if _, err := releasePipelineCases(); err != nil {
		return err
	}
	if slices.ContainsFunc(d.steps, func(step releaseStep) bool { return step.Step == stepPipelineShared || step.Step == stepPipelineTokens }) {
		if err := d.requireOlderVersion(ctx); err != nil {
			return err
		}
	}
	if err := d.confirmCLIs(ctx, clis); err != nil {
		return err
	}
	if err := d.readAPIVersion(ctx); err != nil {
		return err
	}
	return d.requireMachineTypes(ctx)
}

// readAPIVersion records the version the platform runs. It has to be the one
// this tree was built against.
func (d *hardwareReleaseDriver) readAPIVersion(ctx context.Context) error {
	version, _, err := realapi.LandscapeAPIVersion(ctx)
	if err != nil {
		return err
	}
	want, err := realapi.WantAPIVersion(".")
	if err != nil {
		return err
	}
	if version != want {
		return fmt.Errorf("the platform runs API %s, and this tree is for %s", version, want)
	}
	d.progress.Receipt.APIVersion = version
	return nil
}

// checkAPIVersion refuses results from both sides of a platform upgrade.
func (d *hardwareReleaseDriver) checkAPIVersion(ctx context.Context) error {
	version, _, err := realapi.LandscapeAPIVersion(ctx)
	if err == nil && version != d.progress.Receipt.APIVersion {
		err = fmt.Errorf("the platform went from API %s to %s during the run", d.progress.Receipt.APIVersion, version)
	}
	return err
}

func (d *hardwareReleaseDriver) runRequiredSet(ctx context.Context) error {
	from := d.do["FROM"]
	if err := d.restoreProgress(from); err != nil {
		return err
	}
	if path := d.do[realapi.HardwareSweepNames]; from == "" && path != "" {
		if err := writeHardwareJSON(filepath.Join(d.directory, hardwareProgressFile), d.progress); err != nil {
			return err
		}
		if err := realapi.StartHardwareSweep(path, d.do[realapi.HardwareSweepRun], d.do["K0RDENT_ENDPOINT"]); err != nil {
			return err
		}
		if err := d.recordWhatIsThere(ctx); err != nil {
			return err
		}
	}
	if err := d.preservePreviousHardwareProof(from); err != nil {
		return err
	}
	if from != "" {
		if err := d.cleanUpEarlier(ctx); err != nil {
			return err
		}
	}
	fmt.Fprintln(d.report, "Failed-create recovery requires the separate kind.json receipt.")
	run := hardwareRun{previous: slices.Clone(d.progress.Receipt.Steps), runner: d, journal: d.record, report: d.report, ledger: &d.ledger}
	if err := run.schedule(ctx, d.steps, from); err != nil {
		return err
	}
	if d.progress.Receipt.APIVersion != "" {
		if err := d.checkAPIVersion(ctx); err != nil {
			return err
		}
	}
	if err := verifyHardwareReceipt(d.progress.Receipt, d.steps, "", "", true); err != nil {
		return err
	}
	fmt.Fprint(d.report, d.progress.Receipt.Set.report())
	if err := d.checkSource(); err != nil {
		return err
	}
	return writeReleaseReceipt(d.directory, d.progress.Receipt)
}

func (d *hardwareReleaseDriver) preservePreviousHardwareProof(from string) error {
	path := filepath.Join(d.directory, hardwareProofFile)
	_, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if (from == "" && d.do[hardwareOverrideFile] == "") || !slices.ContainsFunc(d.progress.Receipt.Steps, qualifiesForHardwareWait) {
		return requireUnusedProof(d.directory, hardwareProofFile)
	}
	if _, resumeErr := hardwareResumeIndex(d.steps, from, d.progress.Receipt.Steps); resumeErr != nil {
		return resumeErr
	}
	return archiveHardwareProof(path)
}

func archiveHardwareProof(path string) error {
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	archive, err := os.MkdirTemp(filepath.Dir(path), "previous-hardware-proof-")
	if err != nil {
		return err
	}
	return os.Rename(path, filepath.Join(archive, hardwareProofFile))
}

func newHardwareReleaseDriver(e env, report io.Writer) (*hardwareReleaseDriver, error) {
	endpoint, err := hardwareAPIOrigin(e["K0RDENT_ENDPOINT"])
	if err != nil {
		return nil, err
	}
	if e["REAL_API_CONFIRM"] != endpoint.Host {
		return nil, errors.New("set REAL_API_CONFIRM to the exact hardware endpoint host")
	}
	for _, name := range []string{
		"K0RDENT_REGION", "K0RDENT_PROJECT", "REAL_API_KUBE_CONTEXT", "RELEASE_PROOF_DIR", "RELEASE_CLI_DIR",
		"ACC_REAL_CLUSTER_TYPE", "ACC_REAL_WORKER_POOL",
	} {
		if e[name] == "" {
			return nil, fmt.Errorf("set %s before running release hardware checks", name)
		}
	}
	if e[pinnedClusterVersion] != "" {
		return nil, fmt.Errorf("unset %s. The run sizes its clusters from the cluster type's current version, and Terraform would create them from another", pinnedClusterVersion)
	}
	if strings.HasPrefix(e["REAL_API_KUBE_CONTEXT"], "kind-") {
		return nil, errors.New("use a hardware API observation context for release hardware checks")
	}
	outputDir, cliDir, tree, err := releaseRunInputs(e, proofHardware)
	if err != nil {
		return nil, err
	}
	receipt, err := newReleaseReceipt(e, proofHardware, tree)
	if err != nil {
		return nil, err
	}
	legacyScope := hardwareScope(e, endpoint)
	scope := hardwareScopeWithOrderedPools(e, endpoint)
	head, err := checkoutHead()
	if err != nil {
		return nil, err
	}
	e[realapi.HardwareSweepNames] = filepath.Join(outputDir, "hardware-names")
	if e[realapi.HardwareSweepRun], err = sweepRunID(outputDir); err != nil {
		return nil, err
	}
	e["ACC_REAL_PIPELINE_PREFIX"] = "acc-pipeline"
	delete(e, "LIVE_CLUSTER")
	if err := applyHardwareTimeout(e); err != nil {
		return nil, err
	}
	d := &hardwareReleaseDriver{
		progressMu:  new(sync.Mutex),
		legacyScope: legacyScope,
		do:          e, directory: outputDir, cliDir: cliDir, report: &lockedWriter{w: report},
		progress: hardwareProgress{Head: head, SweepRun: e[realapi.HardwareSweepRun], InFlight: map[string]int{}, Scope: scope, Receipt: receipt, Cases: map[string][]string{}},
	}
	d.owner = d
	return d, nil
}

// sweepRunID names the run that a list of created objects belongs to. A saved run
// keeps its name, and any other run gets a new one, in the same directory too.
func sweepRunID(directory string) (string, error) {
	raw, err := os.ReadFile(filepath.Clean(filepath.Join(directory, hardwareProgressFile)))
	switch {
	case errors.Is(err, os.ErrNotExist):
		id := make([]byte, 16)
		_, err = rand.Read(id)
		return hex.EncodeToString(id), err
	case err != nil:
		return "", fmt.Errorf("read previous hardware progress: %w", err)
	}
	var saved hardwareProgress
	if err := json.Unmarshal(raw, &saved); err != nil {
		return "", fmt.Errorf("decode previous hardware progress: %w", err)
	}
	return saved.SweepRun, nil
}

func hardwareScope(e env, endpoint *url.URL) string {
	poll := provider.EnvVar("POLL_INTERVAL")
	e[poll] = provider.DefaultPollInterval.String()
	settings := []string{
		strings.TrimSuffix(endpoint.String(), "/"), e["K0RDENT_REGION"], e["K0RDENT_PROJECT"], e["REAL_API_KUBE_CONTEXT"],
		e["REAL_API_ORGANIZATION_ID"], e["REAL_API_CAPACITY_POOLS"], e["REAL_API_PROMETHEUS_URL"],
		e["REAL_API_CLUSTER_TYPE"], e["ACC_REAL_CLUSTER_TYPE"], e["ACC_REAL_WORKER_POOL"],
		e["ACC_REAL_PIPELINE_NODE_POOL"], e["ACC_REAL_PIPELINE_FAILED_CREATE_POOL"],
		e["ACC_REAL_PIPELINE_FAILED_CREATE_BLOCKER"], e["REAL_API_LANDSCAPE"], e["LIVE_CLUSTER_TYPE"],
		e["LIVE_WORKERS"], e["TF_VAR_cluster_type_id"], e["ACC_REAL_PIPELINE_SCALE_BASE_POOL"],
		e[pipelineScopeProject], e[poll],
	}
	if source := e[poolcapacity.SourceSetting]; source != "" {
		settings = append(settings, source)
	}
	if e[secondProjectSetting] != "" {
		settings = append(settings, secondProjectSetting)
	}
	scope := sha256.Sum256([]byte(strings.Join(settings, "\x00")))
	return fmt.Sprintf("%x", scope)
}

// Older progress used the pool setting as written. Hash an ordered copy for
// new progress so that its scope also matches reordered declarations.
func hardwareScopeWithOrderedPools(e env, endpoint *url.URL) string {
	const setting = "REAL_API_CAPACITY_POOLS"
	pools := strings.Fields(e[setting])
	slices.Sort(pools)
	ordered := maps.Clone(e)
	ordered[setting] = strings.Join(pools, " ")
	return hardwareScope(ordered, endpoint)
}

func (d *hardwareReleaseDriver) matchesHardwareScope(saved string) bool {
	return saved == d.progress.Scope || d.legacyScope != "" && saved == d.legacyScope
}

func hardwareAPIOrigin(raw string) (*url.URL, error) {
	endpoint, err := url.Parse(raw)
	if err != nil || endpoint.Scheme != httpsScheme || endpoint.Hostname() == "" || endpoint.User != nil ||
		endpoint.RawQuery != "" || endpoint.ForceQuery || endpoint.Fragment != "" ||
		strings.EqualFold(endpoint.Hostname(), loopbackHostname) || net.ParseIP(endpoint.Hostname()).IsLoopback() {
		return nil, errors.New("set K0RDENT_ENDPOINT to the HTTPS hardware API origin")
	}
	return endpoint, nil
}

func hardwareGit(c *exec.Cmd) (string, error) {
	if err := execpath.CheckGitOperation(c.Args[1:]); err != nil {
		return "", err
	}
	if err := execpath.Pin(c); err != nil {
		return "", fmt.Errorf("read release checkout: %w", err)
	}
	c.Env = releaseCheckoutGitEnv(c.Environ())
	raw, err := c.Output()
	if err != nil {
		return "", fmt.Errorf("read release checkout: %w", err)
	}
	return strings.TrimSpace(string(raw)), nil
}

// Release proof commands resolve objects from their checkout directory.
func releaseCheckoutGitEnv(environment []string) []string {
	return slices.DeleteFunc(environment, func(entry string) bool {
		name, _, _ := strings.Cut(entry, "=")
		switch name {
		case "GIT_DIR", "GIT_COMMON_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE",
			"GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_NAMESPACE":
			return true
		}
		return false
	})
}

func requireUnusedProof(directory, basename string) error {
	_, err := os.Lstat(filepath.Join(directory, basename))
	switch {
	case err == nil:
		return fmt.Errorf("%s already exists. Use a new proof directory for another complete run", basename)
	case errors.Is(err, os.ErrNotExist):
		return nil
	default:
		return err
	}
}

func (d *hardwareReleaseDriver) restoreProgress(from string) error {
	if err := d.requireFinishedExtras(); err != nil {
		return err
	}
	if from != "" || d.do[hardwareOverrideFile] != "" || d.do[judgeFakeDrift] == "1" {
		return d.loadProgress()
	}
	_, err := os.Lstat(filepath.Join(d.directory, hardwareProgressFile))
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil
	case err != nil:
		return fmt.Errorf("read previous hardware progress: %w", err)
	default:
		return errors.New("this proof directory contains a previous run. Set FROM to resume it or choose a new directory")
	}
}

func (d *hardwareReleaseDriver) loadProgress() error {
	root, err := os.OpenRoot(d.directory)
	if err != nil {
		return fmt.Errorf("open hardware proof directory: %w", err)
	}
	defer root.Close()
	body, err := root.ReadFile(hardwareProgressFile)
	if err != nil {
		return fmt.Errorf("read previous hardware progress: %w", err)
	}
	var progress hardwareProgress
	if decodeErr := json.Unmarshal(body, &progress); decodeErr != nil {
		return fmt.Errorf("decode previous hardware progress: %w", decodeErr)
	}
	if err = d.checkResume(progress); err != nil {
		return err
	}
	if err = d.checkProgress(progress); err != nil {
		return err
	}
	d.progress.Receipt.APIVersion = progress.Receipt.APIVersion
	d.progress.Receipt.Steps = progress.Receipt.Steps
	d.progress.RestRunID = progress.RestRunID
	if progress.Cases != nil {
		d.progress.Cases = progress.Cases
	}
	return nil
}

func (d *hardwareReleaseDriver) checkProgress(progress hardwareProgress) error {
	if d.do[realapi.HardwareSweepNames] != "" && (progress.SweepRun == "" || progress.SweepRun != d.progress.SweepRun) {
		return errors.New("the previous hardware progress doesn't say which run its list of created objects belongs to. Start a new run")
	}
	if !d.matchesHardwareScope(progress.Scope) || progress.Receipt.Environment != proofHardware {
		return errors.New("the previous hardware progress belongs to a different scope")
	}
	tree, err := progress.Receipt.testedTree("")
	if err != nil {
		return fmt.Errorf("read the previous hardware progress tree: %w", err)
	}
	if tree != d.progress.Receipt.Tree {
		return errors.New("the previous hardware progress belongs to a different tree")
	}
	if progress.Receipt.GoVersion != d.progress.Receipt.GoVersion {
		return errors.New("the previous hardware progress used a different Go version")
	}
	if !slices.Equal(progress.Receipt.Set.leftOut(), d.progress.Receipt.Set.leftOut()) {
		return fmt.Errorf("the previous hardware progress belongs to another set of steps. Resume with the same tags and %s", releaseTypeOption)
	}
	if was := progress.Receipt.APIVersion; was != d.progress.Receipt.APIVersion && d.do[hardwareOverrideFile] == "" && d.do[extraFailureNotes] == "" && d.do[judgeFakeDrift] != "1" {
		return fmt.Errorf("the platform ran API %q in the previous attempt and %q now. Start a new run", was, d.progress.Receipt.APIVersion)
	}
	return nil
}

func (d *hardwareReleaseDriver) binary(cli string) string {
	engine, version, _ := strings.Cut(cli, "/")
	return filepath.Join(d.cliDir, engine+"_"+version, engine)
}

func releaseCLIVersionLine(cli string) string {
	engine, version, _ := strings.Cut(cli, "/")
	if engine == "tofu" {
		return "OpenTofu v" + version
	}
	return "Terraform v" + version
}

func (d *hardwareReleaseDriver) confirmCLIs(ctx context.Context, clis []string) error {
	for _, cli := range clis {
		path, err := execpath.Resolve(d.binary(cli))
		if err != nil {
			return fmt.Errorf("check CLI %s: %w", cli, err)
		}
		output, err := pinnedCLIVersion(ctx, path, d.do)
		if err != nil {
			return fmt.Errorf("check CLI %s: %w", cli, err)
		}
		line, _, _ := strings.Cut(string(output), "\n")
		if strings.TrimSpace(line) != releaseCLIVersionLine(cli) {
			return fmt.Errorf("CLI %s did not report its required version", cli)
		}
	}
	return nil
}

func pinnedCLIVersion(ctx context.Context, path string, e env) ([]byte, error) {
	cmd := exec.CommandContext(ctx, path, "version")
	cmd.Env = e.List()
	return cmd.Output()
}

func (d *hardwareReleaseDriver) record(row releaseProofRow, cause error) error {
	if err := d.checkSource(); err != nil {
		return err
	}
	if d.progressMu != nil {
		d.progressMu.Lock()
		defer d.progressMu.Unlock()
	}
	if row.Reason != "" && isUpgradeStep(row.Step) {
		fmt.Fprintf(d.report, "%s %s: %s\n", stageName(row.releaseStep), row.Status, row.Reason)
	}
	if row.Step == stepRest {
		d.progress.RestRunID = row.restRunID
		if row.Status != proofPassed {
			d.progress.RestRunID = ""
		}
		row.restRunID = ""
	}
	d.keepRow(row)
	if row.Step == stepUpgradeWalkthroughs {
		d.recordUpgradeStorage(row)
	}
	if row.Status == proofPassed {
		delete(d.progress.Cases, stageName(row.releaseStep))
	}
	entry := d.journalEntry(row, cause)
	entry.Tier, entry.Decision = hardwareTier(row.releaseStep), d.tierDecision(row)
	return errors.Join(d.appendJournal(entry),
		writeHardwareJSON(filepath.Join(d.directory, hardwareProgressFile), d.progress))
}

// keepRow inserts row in schedule order so the receipt has a consistent order
// even when parallel steps finish out of sequence.
func (d *hardwareReleaseDriver) keepRow(row releaseProofRow) {
	results := &d.progress.Receipt.Steps
	if i := slices.IndexFunc(*results, func(old releaseProofRow) bool { return old.releaseStep == row.releaseStep }); i >= 0 {
		if row.Status == proofSkipped && (*results)[i].Status == proofNotProven {
			return
		}
		(*results)[i] = row
		return
	}
	place := slices.Index(d.steps, row.releaseStep)
	i := slices.IndexFunc(*results, func(old releaseProofRow) bool {
		if old.Step == stepUpgradeStorage {
			old.Step = stepUpgradeWalkthroughs
		}
		return slices.Index(d.steps, old.releaseStep) > place
	})
	if i < 0 {
		i = len(*results)
	}
	*results = slices.Insert(*results, i, row)
}

func (d *hardwareReleaseDriver) journalEntry(row releaseProofRow, cause error) hardwareJournalEntry {
	entry := hardwareJournalEntry{CLI: row.CLI, Step: row.Step,
		Status: row.Status, Reason: row.Reason, PoolGrowth: row.PoolGrowth, ClusterTypeUpgrade: row.ClusterTypeUpgrade, GrowthShown: row.GrowthShown, ClearedTaint: row.ClearedTaint, FakeDrift: row.FakeDrift, Waiting: row.WaitingForHardware, ResultAt: time.Now().UTC()}
	if !row.started.IsZero() {
		entry.Duration = time.Since(row.started).Round(time.Millisecond).String()
	}
	if cause == nil {
		return entry
	}
	entry.Events, entry.Reason = d.recordEvents(row.releaseStep, row.started), cause.Error()
	switch {
	case errors.Is(cause, errPreviousReleaseCreate):
		entry.Failure = "previous release"
	case errors.Is(cause, errHardwareScaleMinimum):
		entry.Failure = "platform cluster type"
	case errors.Is(cause, errHardwareStorageUnavailable):
		entry.Failure = "platform storage"
	case errors.Is(cause, errHardwareCapacityInsufficient):
		entry.Failure = "platform capacity"
	default:
		entry.Failure = "review events"
	}
	return entry
}

func (d *hardwareReleaseDriver) appendJournal(entry hardwareJournalEntry) (err error) {
	path := filepath.Join(d.directory, "hardware-results.jsonl")
	info, err := os.Lstat(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err == nil && !info.Mode().IsRegular() {
		return fmt.Errorf("hardware journal %s is not a regular file", path)
	}
	file, err := openHardwareJournal(path)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	return errors.Join(json.NewEncoder(file).Encode(entry), file.Sync())
}

func openHardwareJournal(path string) (*os.File, error) {
	return cliout.OpenAppend(path, "hardware journal", hardwareJournalNoFollow)
}

func writeHardwareJSON(path string, value any) (err error) {
	file, err := os.CreateTemp(filepath.Dir(path), "hardware-results-*.json")
	if err != nil {
		return err
	}
	enc := json.NewEncoder(file)
	enc.SetIndent("", "  ")
	if err := errors.Join(enc.Encode(value), file.Sync(), file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}
