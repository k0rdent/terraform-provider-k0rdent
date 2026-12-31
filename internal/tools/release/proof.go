package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/cliout"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/hardwareset"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/poolcapacity"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

const hardwareTerraform = "terraform/1.15.5"
const proofPassed = "passed"
const proofFailed = "failed"
const treeReceiptVersion = 2
const sourceReceiptVersion = 3

const (
	stepPreflight = hardwareset.Preflight
	stepUpgrade   = hardwareset.Upgrade
	stepPipeline  = "pipeline"
	stepSmoke     = "smoke"
	stepStorage   = hardwareset.Storage
	stepRest      = hardwareset.Rest
	stepSweep     = hardwareset.Sweep
	proofHardware = "hardware"
	httpsScheme   = "https"
)

type releaseReceipt struct {
	GoVersion      string            `json:"go_version"`
	Version        int               `json:"version"`
	Environment    string            `json:"environment"`
	Commit         string            `json:"commit,omitempty"`
	Tree           string            `json:"tree,omitempty"`
	Source         string            `json:"source,omitempty"`
	Record         string            `json:"record,omitempty"`
	Steps          []releaseProofRow `json:"steps"`
	CapacitySource string            `json:"capacity_source,omitempty"`
	// ProvenOnKind names the checks that the hardware run left to the kind
	// receipt of the same tree and API version.
	ProvenOnKind []string `json:"proven_on_kind,omitempty"`
	// SecondProject lists which of those checks a kind run passed on each CLI.
	SecondProject []releaseStep `json:"second_project,omitempty"`
	// APIVersion is what the platform reported from the first step to the last.
	APIVersion string            `json:"api_version,omitempty"`
	Override   *hardwareOverride `json:"override,omitempty"`
	// Set is the part of the required set that this release runs. Without it the
	// receipt has to hold every step.
	Set *hardwareSet `json:"set,omitempty"`
	// Extra holds the results of the extra set. The proof is complete without it.
	Extra []extraProofRow `json:"extra,omitempty"`
}

func (r releaseReceipt) checkGoVersion(dir, rev string) error {
	raw, err := proofBlob(dir, rev, ".go-release-version")
	if err != nil {
		return fmt.Errorf("read release Go version: %w", err)
	}
	pin := strings.TrimSpace(string(raw))
	if !cliPatchVersion.MatchString(pin) || r.GoVersion != "go"+pin {
		return fmt.Errorf("release Go version %q does not match .go-release-version %q", r.GoVersion, pin)
	}
	return nil
}

func newReleaseReceipt(e env, environment, tree string) (releaseReceipt, error) {
	source, err := sourceTree("", tree)
	if err != nil {
		return releaseReceipt{}, fmt.Errorf("the tested tree %w", err)
	}
	r := releaseReceipt{Version: sourceReceiptVersion, Environment: environment, Tree: tree, Source: source, GoVersion: runtime.Version()}
	if environment == proofHardware {
		r.CapacitySource = cmp.Or(e[poolcapacity.SourceSetting], poolcapacity.QuotaPrometheus)
		if r.ProvenOnKind, err = checksLeftToKind(e); err != nil {
			return releaseReceipt{}, err
		}
	}
	if err := r.checkGoVersion("", tree); err != nil {
		return releaseReceipt{}, err
	}
	// Use the runner's exact toolchain for the provider builds it starts.
	e["GOTOOLCHAIN"] = r.GoVersion
	return r, nil
}

type releaseStep struct {
	CLI  string `json:"cli"`
	Step string `json:"step"`
}

type releaseProofRow struct {
	releaseStep
	Status     string `json:"status"`
	Reason     string `json:"reason,omitempty"`
	PoolGrowth string `json:"pool_growth,omitempty"`
	// ClusterTypeUpgrade is rest's in-place upgrade verdict.
	ClusterTypeUpgrade string `json:"cluster_type_upgrade,omitempty"`
	// GrowthShown is the growth that rest showed, growthBeside or growthFromZero.
	GrowthShown string `json:"growth_shown,omitempty"`
	// ClearedTaint is taintStayedAway, taintPutBack, or taintUnproven.
	ClearedTaint string `json:"cleared_taint,omitempty"`
	// WorkerMaximum is the most nodes any worker pool of the cluster type holds. Only
	// a growth from zero records it, and only a maximum of one allows that growth.
	WorkerMaximum int64 `json:"worker_maximum,omitempty"`
	// FakeDrift is the verdict on the recordings that rest made. It never
	// changes Status, and a release needs both.
	FakeDrift          string `json:"fake_drift,omitempty"`
	WaitingForHardware bool   `json:"waiting_for_hardware,omitempty"`
	// restRunID travels with the attempt's result into hardware progress.
	restRunID string
	// started is when the step's first case began. Only the journal uses it.
	started time.Time
}

const acceptWaitingHardware = "ACCEPT_TIER_3_HARDWARE_WAIT"

func verifyProofCommand(args []string, e env, stdout, stderr *cliout.Writer) int {
	if len(args) != 4 {
		stderr.Println("usage: release proof COMMIT CI_WORKFLOW KIND_RECEIPT HARDWARE_RECEIPT")
		return 2
	}
	receipts := map[string]string{"kind": args[2], proofHardware: args[3]}
	read := func(environment string) ([]byte, error) {
		return os.ReadFile(receipts[environment])
	}
	clis, err := requiredReleaseCLIs(args[1])
	var hardware releaseReceipt
	if err == nil {
		hardware, err = verifyReleaseProof(args[0], "", e["RELEASE_TAG"], clis, read, e[acceptWaitingHardware] == "1")
	}
	if err != nil {
		stderr.Printf("release proof: %v\n", err)
		return 1
	}
	stdout.Printf("Kind and hardware receipts cover commit %s.\n", args[0])
	stdout.Printf("%s%s%s", hardware.releaseNotes(), hardware.Set.report(), extraReport(hardware.Extra, hardwareExtraSteps(clis)))
	return 0
}

var proofCommit = regexp.MustCompile(`^[0-9a-f]{40}$`)
var cliPatchVersion = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)

type proofReceiptReader func(environment string) ([]byte, error)

// verifyReleaseProof returns the hardware receipt once both receipts prove the
// release.
func verifyReleaseProof(commit, dir, tag string, clis []string, read proofReceiptReader, acceptWait bool) (releaseReceipt, error) {
	var none releaseReceipt
	if !proofCommit.MatchString(commit) {
		return none, errors.New("expected the full tag commit SHA")
	}
	kind, err := readReleaseReceipt(read, dir, "kind", commit)
	if err != nil {
		return none, err
	}
	if kind.CapacitySource != "" {
		return none, errors.New("kind receipts cannot contain a hardware capacity source")
	}
	if len(kind.ProvenOnKind) != 0 {
		return none, errors.New("kind receipts cannot leave checks to another run")
	}
	if kind.Override != nil || kind.Set != nil || len(kind.Extra) != 0 {
		return none, errors.New("kind receipts cannot contain a hardware override, a hardware set or extra hardware tests")
	}
	if stepsErr := verifyReceiptSteps("kind", kind.Steps, kindReleaseSteps(clis), false); stepsErr != nil {
		return none, stepsErr
	}
	hardware, err := readReleaseReceipt(read, dir, proofHardware, commit)
	if err != nil {
		return none, err
	}
	required, err := hardware.verifySet(dir, commit, tag, hardwareReleaseSteps(clis))
	if err != nil {
		return none, err
	}
	if err := verifyHardwareReceipt(hardware, required, tag, dir, acceptWait); err != nil {
		return none, err
	}
	if err := hardware.verifyKindProof(kind, clis); err != nil {
		return none, err
	}
	return hardware, verifyExtraRows(hardware.Extra, hardwareExtraSteps(clis), dir)
}

func (r releaseReceipt) releaseNotes() string {
	return r.kindNotes() + r.growthNotes() + r.clearedTaintNotes() + r.clusterTypeUpgradeNotes() + r.Override.releaseNotes() + extraNotes(r.Extra)
}

var workflowHeaders = regexp.MustCompile(`(?m)^([a-zA-Z0-9_-]+):[^\r\n]*`)
var workflowJobHeaders = regexp.MustCompile(`(?m)^  ([a-zA-Z0-9_-]+):[^\r\n]*`)
var workflowJobOptionHeaders = regexp.MustCompile(`(?m)^    ([a-zA-Z0-9_-]+):[^\r\n]*`)
var workflowStrategyHeaders = regexp.MustCompile(`(?m)^      ([a-zA-Z0-9_-]+):[^\r\n]*`)

func requiredReleaseCLIs(path string) ([]string, error) {
	body, err := cliout.ReadSelectedFile(path)
	if err != nil {
		return nil, fmt.Errorf("read the CI workflow: %w", err)
	}
	return parseReleaseCLIs(string(body))
}

func parseReleaseCLIs(workflow string) ([]string, error) {
	jobs, err := workflowSection(workflow, "jobs", workflowHeaders)
	if err != nil {
		return nil, err
	}
	terraform, err := acceptancePins(jobs, "testacc", "terraform", 3)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(terraform, hardwareTerraform) {
		return nil, fmt.Errorf("the Terraform acceptance matrix is missing the hardware pin %s", hardwareTerraform)
	}
	tofu, err := acceptancePins(jobs, "testacc-opentofu", "tofu", 2)
	if err != nil {
		return nil, err
	}
	return append(terraform, tofu...), nil
}

func workflowSection(source, name string, headers *regexp.Regexp) (string, error) {
	sections := headers.FindAllStringSubmatchIndex(source, -1)
	var body string
	for i, section := range sections {
		if source[section[2]:section[3]] != name {
			continue
		}
		if body != "" {
			return "", fmt.Errorf("the CI workflow defines %s more than once", name)
		}
		end := len(source)
		if i+1 < len(sections) {
			end = sections[i+1][0]
		}
		body = source[section[1]:end]
	}
	if body == "" {
		return "", fmt.Errorf("the CI workflow is missing %s", name)
	}
	return body, nil
}

func acceptancePins(jobs, job, cli string, count int) ([]string, error) {
	body, err := workflowSection(jobs, job, workflowJobHeaders)
	if err != nil {
		return nil, err
	}
	strategy, err := workflowSection(body, "strategy", workflowJobOptionHeaders)
	if err != nil {
		return nil, fmt.Errorf("CI job %s: %w", job, err)
	}
	matrix, err := workflowSection(strategy, "matrix", workflowStrategyHeaders)
	if err != nil {
		return nil, fmt.Errorf("CI job %s: %w", job, err)
	}
	return releaseMatrixPins(matrix, job, cli, count)
}

func releaseMatrixPins(matrix, job, cli string, count int) ([]string, error) {
	pattern := regexp.MustCompile(`(?m)^        ` + cli + `:[ \t]*\[([^\r\n\]]*)\][ \t]*(?:#[^\r\n]*)?\r?$`)
	matches := pattern.FindAllStringSubmatch(matrix, -1)
	if len(matches) != 1 {
		return nil, fmt.Errorf("the CI job %s needs one inline %s acceptance matrix", job, cli)
	}
	versions := strings.Split(matches[0][1], ",")
	if len(versions) != count {
		return nil, fmt.Errorf("the CI job %s must pin %d %s versions", job, count, cli)
	}
	pins := make([]string, 0, count)
	for _, version := range versions {
		version = unquoteVersion(strings.TrimSpace(version))
		pin := cli + "/" + version
		if !cliPatchVersion.MatchString(version) || slices.Contains(pins, pin) {
			return nil, fmt.Errorf("the CI job %s has an invalid or duplicate %s pin %q", job, cli, version)
		}
		pins = append(pins, pin)
	}
	return pins, nil
}

func unquoteVersion(value string) string {
	if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[0] == value[len(value)-1] {
		return value[1 : len(value)-1]
	}
	return value
}

func kindRunSteps(clis []string) []releaseStep {
	var steps []releaseStep
	for _, cli := range clis {
		for _, name := range []string{"verify", stepUpgrade, stepPipeline} {
			steps = append(steps, releaseStep{cli, name})
		}
	}
	return steps
}

func kindFailedCreateSteps(cli string) []releaseStep {
	var steps []releaseStep
	for _, name := range failedCreateCases {
		steps = append(steps, releaseStep{cli, name})
	}
	return steps
}

func kindReleaseSteps(clis []string) []releaseStep {
	steps := kindRunSteps(clis)
	for _, cli := range clis {
		steps = append(steps, kindFailedCreateSteps(cli)...)
	}
	return steps
}

// hardwareReleaseSteps lists the required steps. Each runs once.
// hardwareTerraform runs the recovery workflow and sweep. The other CLI
// versions split the remaining steps. Each of the four versions also tests the
// shared cluster and destroys a cluster of its own while it's creating.
func hardwareReleaseSteps(clis []string) []releaseStep {
	turns := slices.DeleteFunc(slices.Clone(clis), func(cli string) bool { return cli == hardwareTerraform })
	var steps []releaseStep
	for _, name := range slices.Concat(hardwareStages, []string{stepSweep}) {
		step := releaseStep{hardwareTerraform, name}
		if turn := slices.Index(turnStages, name); len(turns) != 0 && turn >= 0 {
			step.CLI = turns[turn%len(turns)]
		}
		steps = append(steps, step)
	}
	return steps
}

func readReleaseReceipt(read proofReceiptReader, dir, environment, commit string) (releaseReceipt, error) {
	raw, err := read(environment)
	if err != nil {
		return releaseReceipt{}, fmt.Errorf("read %s receipt: %w", environment, err)
	}
	record, err := decodeReleaseReceipt(raw)
	if err != nil {
		return releaseReceipt{}, fmt.Errorf("decode %s receipt: %w", environment, err)
	}
	if record.Environment != environment {
		return releaseReceipt{}, fmt.Errorf("%s receipt describes environment %q", environment, record.Environment)
	}
	if err := record.verifySource(dir, commit); err != nil {
		return releaseReceipt{}, fmt.Errorf("%s receipt %w", environment, err)
	}
	if err := record.checkGoVersion(dir, commit); err != nil {
		return releaseReceipt{}, fmt.Errorf("%s receipt %w", environment, err)
	}
	return record, nil
}

// verifySource holds versions 1 and 2 to the exact tested tree. They can't
// show that a changed tree differs only in the records.
func (r releaseReceipt) verifySource(dir, commit string) error {
	if r.Version < sourceReceiptVersion && (r.Source != "" || r.Record != "") {
		return fmt.Errorf("has version 3 fields in version %d", r.Version)
	}
	if r.Version == 1 && r.Tree == "" && r.Commit == commit {
		return nil
	}
	actual, err := r.testedTree(dir)
	if err != nil {
		return err
	}
	expected, err := releaseTree(dir, commit)
	if err != nil {
		return fmt.Errorf("cannot compare with the tagged tree: %w", err)
	}
	if r.Version == sourceReceiptVersion {
		return r.verifyRecordCommit(dir, expected)
	}
	if actual != expected {
		return fmt.Errorf("is for tree %s, want %s", actual, expected)
	}
	return nil
}

func (r releaseReceipt) testedTree(dir string) (string, error) {
	switch r.Version {
	case 1:
		if r.Tree != "" || !proofCommit.MatchString(r.Commit) {
			return "", errors.New("needs a full tested commit SHA in version 1")
		}
		tested, err := releaseTree(dir, r.Commit)
		if err != nil {
			return "", fmt.Errorf("is for commit %s, whose tree could not be read: %w", r.Commit, err)
		}
		return tested, nil
	case treeReceiptVersion, sourceReceiptVersion:
		if r.Commit != "" || !proofCommit.MatchString(r.Tree) {
			return "", fmt.Errorf("needs a full tested tree SHA in version %d", r.Version)
		}
		return r.Tree, nil
	default:
		return "", fmt.Errorf("has unsupported version %d", r.Version)
	}
}

func verifyHardwareReceiptOrder(rows []releaseProofRow, required []releaseStep) error {
	if rows[len(rows)-1].Step != stepSweep {
		return errors.New("hardware receipt must record the sweep after all other steps")
	}
	for i, step := range required {
		if actual := rows[i].releaseStep; actual != step {
			return fmt.Errorf("hardware receipt has %s %s before %s %s", actual.CLI, actual.Step, step.CLI, step.Step)
		}
	}
	return nil
}

func decodeReleaseReceipt(data []byte) (releaseReceipt, error) {
	var record releaseReceipt
	err := decodeProofJSON(data, &record)
	return record, err
}

func decodeProofJSON(data []byte, value any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		return err
	}
	if err := decoder.Decode(new(json.RawMessage)); !errors.Is(err, io.EOF) {
		return errors.New("expected a single JSON value")
	}
	return nil
}

// verifyRest checks what the hardware step rest has to show besides its status.
func (r releaseProofRow) verifyRest() error {
	if r.PoolGrowth != proofPassed {
		return fmt.Errorf("hardware receipt lacks a pass for %s", testmatrix.HardwarePoolGrowth)
	}
	if err := errors.Join(r.verifyGrowthShown(), r.verifyClearedTaint(), r.verifyClusterTypeUpgrade()); err != nil {
		return err
	}
	if r.FakeDrift != proofPassed {
		return fmt.Errorf("%w. It says %q", errFakeDriftUnproven, r.FakeDrift)
	}
	return nil
}

func verifyReceiptSteps(environment string, rows []releaseProofRow, required []releaseStep, acceptWait bool) error {
	seen := make(map[releaseStep]bool, len(required))
	for _, row := range rows {
		key := row.releaseStep
		switch {
		case !slices.Contains(required, key):
			return fmt.Errorf("%s receipt has unexpected step %q %q", environment, key.CLI, key.Step)
		case seen[key]:
			return fmt.Errorf("%s receipt has duplicate step %s %s", environment, key.CLI, key.Step)
		}
		if err := verifyReceiptStatus(environment, row, acceptWait); err != nil {
			return err
		}
		if environment == proofHardware && row.Step == stepRest {
			if err := row.verifyRest(); err != nil {
				return err
			}
		}
		seen[key] = true
	}
	for _, key := range required {
		if !seen[key] {
			return fmt.Errorf("%s receipt is missing required step %s %s", environment, key.CLI, key.Step)
		}
	}
	return nil
}

func verifyReceiptStatus(environment string, row releaseProofRow, acceptWait bool) error {
	switch {
	case row.WaitingForHardware && (environment != proofHardware || !qualifiesForHardwareWait(row)):
		return fmt.Errorf("%s receipt cannot defer %s %s for hardware", environment, row.CLI, row.Step)
	case row.WaitingForHardware && !acceptWait:
		return fmt.Errorf("hardware receipt step %s %s is waiting for hardware and requires a release decision", row.CLI, row.Step)
	case !row.WaitingForHardware && row.Status != proofPassed:
		return fmt.Errorf("%s receipt step %s %s has status %q", environment, row.CLI, row.Step, row.Status)
	}
	return nil
}

func qualifiesForHardwareWait(row releaseProofRow) bool {
	return hardwareTier(row.releaseStep) == 3 && row.Status == proofFailed && row.WaitingForHardware && strings.TrimSpace(row.Reason) != ""
}
