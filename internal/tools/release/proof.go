package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/cliout"
)

const hardwareTerraform = "terraform/1.15.5"
const proofPassed = "passed"
const proofFailed = "failed"
const mixedPoolPlatformAsk = 22
const treeReceiptVersion = 2
const sourceReceiptVersion = 3

const (
	stepPreflight = "preflight"
	stepUpgrade   = "upgrade"
	stepPipeline  = "pipeline"
	stepSmoke     = "smoke"
	stepStorage   = "storage"
	stepRest      = "rest"
	stepSweep     = "sweep"
	proofHardware = "hardware"
	httpsScheme   = "https"
)

type releaseReceipt struct {
	GoVersion   string            `json:"go_version"`
	Version     int               `json:"version"`
	Environment string            `json:"environment"`
	Commit      string            `json:"commit,omitempty"`
	Tree        string            `json:"tree,omitempty"`
	Source      string            `json:"source,omitempty"`
	Record      string            `json:"record,omitempty"`
	Steps       []releaseProofRow `json:"steps"`
	Override    *hardwareOverride `json:"override,omitempty"`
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
	Status             string `json:"status"`
	Reason             string `json:"reason,omitempty"`
	WaitingForHardware bool   `json:"waiting_for_hardware,omitempty"`
	WaitingForPlatform int    `json:"waiting_for_platform,omitempty"`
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
	var notes string
	if err == nil {
		notes, err = verifyReleaseProof(args[0], "", e["RELEASE_TAG"], clis, read, e[acceptWaitingHardware] == "1")
	}
	if err != nil {
		stderr.Printf("release proof: %v\n", err)
		return 1
	}
	stdout.Printf("Kind and hardware receipts cover commit %s.\n", args[0])
	if notes != "" {
		stdout.Printf("%s", notes)
	}
	return 0
}

var proofCommit = regexp.MustCompile(`^[0-9a-f]{40}$`)
var cliPatchVersion = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)

type proofReceiptReader func(environment string) ([]byte, error)

func verifyReleaseProof(commit, dir, tag string, clis []string, read proofReceiptReader, acceptWait bool) (string, error) {
	if !proofCommit.MatchString(commit) {
		return "", errors.New("expected the full tag commit SHA")
	}
	kind, err := readReleaseReceipt(read, dir, "kind", commit)
	if err != nil {
		return "", err
	}
	if kind.Override != nil {
		return "", errors.New("kind receipts cannot contain a hardware override")
	}
	if stepsErr := verifyReceiptSteps("kind", kind.Steps, kindReleaseSteps(clis), false); stepsErr != nil {
		return "", stepsErr
	}
	hardware, err := readReleaseReceipt(read, dir, proofHardware, commit)
	if err != nil {
		return "", err
	}
	if err := verifyHardwareReceipt(hardware, hardwareReleaseSteps(clis), tag, dir, acceptWait); err != nil {
		return "", err
	}
	return hardware.Override.releaseNotes(), nil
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

func hardwareReleaseSteps(clis []string) []releaseStep {
	var steps []releaseStep
	for _, name := range tierOneHardwareStages {
		steps = append(steps, releaseStep{hardwareTerraform, name})
	}
	for _, name := range []string{stepSmoke, stepPipeline} {
		for _, cli := range clis {
			if cli != hardwareTerraform {
				steps = append(steps, releaseStep{cli, name})
			}
		}
	}
	for _, name := range []string{stepStorage, stepRest, stepSweep} {
		steps = append(steps, releaseStep{hardwareTerraform, name})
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

func verifyReceiptSteps(environment string, rows []releaseProofRow, required []releaseStep, acceptWait bool) error {
	seen := make(map[releaseStep]bool, len(required))
	for _, row := range rows {
		key := row.releaseStep
		switch {
		case !slices.Contains(required, key):
			return fmt.Errorf("%s receipt has unexpected step %q %q", environment, key.CLI, key.Step)
		case seen[key]:
			return fmt.Errorf("%s receipt has duplicate step %s %s", environment, key.CLI, key.Step)
		case row.WaitingForPlatform != 0 && !qualifiesForPlatformWait(environment, row):
			return fmt.Errorf("%s receipt cannot defer %s %s for platform ask %d", environment, row.CLI, row.Step, row.WaitingForPlatform)
		case row.WaitingForHardware && (environment != proofHardware || !qualifiesForHardwareWait(row)):
			return fmt.Errorf("%s receipt cannot defer %s %s for hardware", environment, key.CLI, key.Step)
		case row.WaitingForHardware && !acceptWait:
			return fmt.Errorf("hardware receipt step %s %s is waiting for hardware and requires a release decision", key.CLI, key.Step)
		case !row.WaitingForHardware && row.Status != proofPassed:
			return fmt.Errorf("%s receipt step %s %s has status %q", environment, key.CLI, key.Step, row.Status)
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

func qualifiesForHardwareWait(row releaseProofRow) bool {
	return hardwareTier(row.releaseStep) == 3 && row.Status == proofFailed && row.WaitingForHardware && strings.TrimSpace(row.Reason) != ""
}

func qualifiesForPlatformWait(environment string, row releaseProofRow) bool {
	return environment == "kind" && row.Step == stepPipeline && row.Status == proofPassed &&
		row.WaitingForPlatform == mixedPoolPlatformAsk && !row.WaitingForHardware && strings.TrimSpace(row.Reason) != ""
}
