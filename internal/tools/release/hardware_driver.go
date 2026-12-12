package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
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

	"github.com/k0rdent/terraform-provider-k0rdent/internal/cliout"
)

const (
	hardwareProgressFile = "hardware-progress.json"
	hardwareProofFile    = "hardware.json"
)

type hardwareReleaseDriver struct {
	do        env
	directory string
	cliDir    string
	progress  hardwareProgress
	report    io.Writer
	steps     []releaseStep
	pipeline  []string
	current   releaseStep
	started   time.Time
}

type hardwareProgress struct {
	Scope   string         `json:"scope"`
	Receipt releaseReceipt `json:"receipt"`
}

type hardwareJournalEntry struct {
	Tier     int       `json:"tier"`
	CLI      string    `json:"cli"`
	Step     string    `json:"step"`
	Status   string    `json:"status"`
	Reason   string    `json:"reason,omitempty"`
	Duration string    `json:"duration,omitempty"`
	ResultAt time.Time `json:"result_at"`
	Events   string    `json:"events,omitempty"`
	Decision string    `json:"decision,omitempty"`
	Failure  string    `json:"failure_source,omitempty"`
	Waiting  bool      `json:"waiting_for_hardware,omitempty"`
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
	clis, err := requiredReleaseCLIs(".github/workflows/ci.yml")
	if err != nil {
		return err
	}
	driver.steps = hardwareReleaseSteps(clis)
	driver.pipeline, err = releasePipelineCases()
	if err != nil {
		return err
	}
	if err := driver.confirmCLIs(ctx, clis); err != nil {
		return err
	}
	if err := driver.restoreProgress(e["FROM"]); err != nil {
		return err
	}
	if err := driver.preservePreviousHardwareProof(e["FROM"]); err != nil {
		return err
	}
	if err := runHardwareRelease(ctx, driver.steps, driver.progress.Receipt.Steps, e["FROM"], driver.run, driver.record); err != nil {
		return err
	}
	if err := verifyReceiptSteps(proofHardware, driver.progress.Receipt.Steps, driver.steps, true); err != nil {
		return err
	}
	return writeHardwareJSON(filepath.Join(driver.directory, hardwareProofFile), driver.progress.Receipt)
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
	if from == "" || !slices.ContainsFunc(d.progress.Receipt.Steps, qualifiesForHardwareWait) {
		return requireUnusedProof(d.directory, hardwareProofFile)
	}
	if _, resumeErr := hardwareResumeIndex(d.steps, from, d.progress.Receipt.Steps); resumeErr != nil {
		return resumeErr
	}
	archive, err := os.MkdirTemp(d.directory, "previous-hardware-proof-")
	if err != nil {
		return err
	}
	return os.Rename(path, filepath.Join(archive, hardwareProofFile))
}

func newHardwareReleaseDriver(e env, report io.Writer) (*hardwareReleaseDriver, error) {
	endpoint, err := url.Parse(e["K0RDENT_ENDPOINT"])
	if err != nil || endpoint.Scheme != httpsScheme || endpoint.Hostname() == "" || endpoint.User != nil ||
		endpoint.RawQuery != "" || endpoint.ForceQuery || endpoint.Fragment != "" ||
		strings.EqualFold(endpoint.Hostname(), loopbackHostname) || net.ParseIP(endpoint.Hostname()).IsLoopback() {
		return nil, errors.New("set K0RDENT_ENDPOINT to the HTTPS hardware API origin")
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
	if strings.HasPrefix(e["REAL_API_KUBE_CONTEXT"], "kind-") {
		return nil, errors.New("use a hardware API observation context for release hardware checks")
	}
	if scopeErr := requirePipelineScopeProject(e); scopeErr != nil {
		return nil, scopeErr
	}
	outputDir, cliDir, tree, err := releaseRunInputs(e, proofHardware)
	if err != nil {
		return nil, err
	}
	scope := sha256.Sum256([]byte(strings.Join([]string{
		strings.TrimSuffix(endpoint.String(), "/"), e["K0RDENT_REGION"], e["K0RDENT_PROJECT"], e["REAL_API_KUBE_CONTEXT"],
		e["REAL_API_ORGANIZATION_ID"], e["REAL_API_CAPACITY_POOLS"], e["REAL_API_PROMETHEUS_URL"],
		e["REAL_API_CLUSTER_TYPE"], e["ACC_REAL_CLUSTER_TYPE"], e["ACC_REAL_WORKER_POOL"],
		e["ACC_REAL_PIPELINE_NODE_POOL"], e["ACC_REAL_PIPELINE_FAILED_CREATE_POOL"],
		e["ACC_REAL_PIPELINE_FAILED_CREATE_BLOCKER"], e["REAL_API_LANDSCAPE"], e["LIVE_CLUSTER_TYPE"],
		e[pipelineScopeProject],
	}, "\x00")))
	return &hardwareReleaseDriver{
		do: e, directory: outputDir, cliDir: cliDir, report: report,
		progress: hardwareProgress{Scope: fmt.Sprintf("%x", scope), Receipt: releaseReceipt{
			Version: treeReceiptVersion, Environment: proofHardware, Tree: tree,
		}},
	}, nil
}

func hardwareGit(args ...string) (string, error) {
	c := exec.Command("git", args...) //nolint:gosec // the callers pass fixed Git subcommands
	raw, err := c.Output()
	if err != nil {
		return "", fmt.Errorf("read release checkout: %w", err)
	}
	return strings.TrimSpace(string(raw)), nil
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
	file := filepath.Join(d.directory, hardwareProgressFile)
	body, err := os.ReadFile(file) //nolint:gosec // the operator's release proof directory
	if errors.Is(err, os.ErrNotExist) && from == "" {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read previous hardware progress: %w", err)
	}
	if from == "" {
		return errors.New("this proof directory contains a previous run. Set FROM to resume it or choose a new directory")
	}
	var progress hardwareProgress
	if decodeErr := json.Unmarshal(body, &progress); decodeErr != nil {
		return fmt.Errorf("decode previous hardware progress: %w", decodeErr)
	}
	if progress.Scope != d.progress.Scope || progress.Receipt.Environment != proofHardware {
		return errors.New("the previous hardware progress belongs to a different scope")
	}
	tree, err := progress.Receipt.testedTree("")
	if err != nil {
		return fmt.Errorf("read the previous hardware progress tree: %w", err)
	}
	if tree != d.progress.Receipt.Tree {
		return errors.New("the previous hardware progress belongs to a different tree")
	}
	d.progress.Receipt.Steps = progress.Receipt.Steps
	return nil
}

func (d *hardwareReleaseDriver) binary(cli string) string {
	engine, version, _ := strings.Cut(cli, "/")
	return filepath.Join(d.cliDir, engine+"_"+version, engine)
}

func (d *hardwareReleaseDriver) confirmCLIs(ctx context.Context, clis []string) error {
	for _, cli := range clis {
		engine, version, _ := strings.Cut(cli, "/")
		label := "Terraform"
		if engine == "tofu" {
			label = "OpenTofu"
		}
		cmd := exec.CommandContext(ctx, d.binary(cli), "version") //nolint:gosec // the operator's pinned CLI binaries
		cmd.Env = d.do.List()
		output, err := cmd.Output()
		if err != nil {
			return fmt.Errorf("check CLI %s: %w", cli, err)
		}
		line, _, _ := strings.Cut(string(output), "\n")
		if strings.TrimSpace(line) != label+" v"+version {
			return fmt.Errorf("CLI %s did not report its required version", cli)
		}
	}
	return nil
}

func (d *hardwareReleaseDriver) record(row releaseProofRow, cause error) error {
	results := &d.progress.Receipt.Steps
	index := slices.IndexFunc(*results, func(old releaseProofRow) bool { return old.releaseStep == row.releaseStep })
	if index < 0 {
		*results = append(*results, row)
	} else {
		(*results)[index] = row
	}
	entry := hardwareJournalEntry{Tier: hardwareTier(row.releaseStep), CLI: row.CLI, Step: row.Step,
		Status: row.Status, Reason: row.Reason, Waiting: row.WaitingForHardware, ResultAt: time.Now().UTC()}
	if d.current == row.releaseStep && !d.started.IsZero() {
		entry.Duration = time.Since(d.started).Round(time.Millisecond).String()
	}
	if cause != nil {
		entry.Events, entry.Reason = d.recordEvents(row.releaseStep), cause.Error()
		entry.Failure = "review events"
		if errors.Is(cause, errHardwareCapacityInsufficient) {
			entry.Failure = "platform capacity"
		}
		if errors.Is(cause, errHardwareStorageUnavailable) {
			entry.Failure = "platform storage"
		}
		if errors.Is(cause, errHardwareWalkthroughSize) {
			entry.Failure = "walkthrough configuration"
		}
	}
	entry.Decision = d.tierDecision(row.releaseStep)
	return errors.Join(d.appendJournal(entry),
		writeHardwareJSON(filepath.Join(d.directory, hardwareProgressFile), d.progress))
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
