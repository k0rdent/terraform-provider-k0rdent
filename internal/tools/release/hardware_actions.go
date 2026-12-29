package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/execpath"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

const (
	hardwareInterruptGrace  = 45 * time.Second
	releaseUpgradeTestFlags = "TESTACC_FLAGS=-count=1 -timeout 24h -parallel 8 -v"
)

func (d *hardwareReleaseDriver) run(ctx context.Context, step releaseStep) error {
	d.current = step
	d.upgradeNote = ""
	d.started = time.Now().UTC()
	if err := ctx.Err(); err != nil {
		return err
	}
	if step.Step == stepStorage {
		if err := checkHardwareStorage(ctx, d.do); err != nil {
			return err
		}
	}
	if checksHardwareCapacity(step) {
		if err := d.checkStepCapacity(ctx, step); err != nil {
			return err
		}
	}
	if isHardwarePipeline(step.Step) {
		return d.runPipeline(ctx, step)
	}
	var command []string
	switch step.Step {
	case stepPreflight:
		command = []string{"live-preflight", "LIVE_CONFIRM=" + d.do["REAL_API_CONFIRM"]}
	case stepUpgrade:
		command = []string{"upgrade-test-real", "UPGRADE_CLIS=" + d.binary(step.CLI),
			"UPGRADE_REAL_CONFIRM=" + d.do["REAL_API_CONFIRM"], "UPGRADE_KEEP=1", "DIRS=", releaseUpgradeTestFlags, "TF_VAR_worker_counts={}"}
	case stepSmoke:
		command = []string{"testacc-real", "ACC_REAL_CONFIRM=" + d.do["REAL_API_CONFIRM"],
			"TESTACC_REAL_PARALLEL=1", releaseSmokeFilter}
	case stepStorage:
		command = []string{"live-storage", "LIVE_CONFIRM=" + d.do["REAL_API_CONFIRM"], "LIVE_KEEP=0",
			"TF_VAR_cluster_type_id=" + hardwareStorageType(d.do)}
	case stepRest:
		command = []string{"real-api-check-hardware", "REAL_API_KEEP=0", "REAL_API_BUILD_OFF=", "TF_VAR_worker_counts={}"}
	case stepSweep:
		command = []string{stepSweep, "SWEEP_CONFIRM=" + d.do["REAL_API_CONFIRM"],
			"SWEEP_REGION=" + d.do["K0RDENT_REGION"]}
	default:
		return fmt.Errorf("no hardware command for %s", step.Step)
	}
	return d.runMake(ctx, step, append(command, "TF_BIN="+d.binary(step.CLI)), nil)
}

func checksHardwareCapacity(step releaseStep) bool {
	return step.Step != stepSweep
}

func hardwareLogPrefix(step releaseStep) string {
	return step.Step + "-" + strings.ReplaceAll(step.CLI, "/", "-")
}

var (
	releaseCLIPath     = regexp.MustCompile(`^/[A-Za-z0-9_./+-]+$`)
	releaseMakeAtom    = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.:/+-]*$`)
	releaseRunPattern  = regexp.MustCompile(`^\^(TestAcc[A-Za-z0-9_]+\\z(/\^[A-Za-z0-9_-]+\\z)?|\(TestAcc[A-Za-z0-9_]+(\|TestAcc[A-Za-z0-9_]+)*\)\\z)$`)
	releaseConfirmHost = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9.-]*|\[[A-Fa-f0-9:]+\])(:[0-9]+)?$`)
	releaseWaitSeconds = regexp.MustCompile(`^[0-9]+$`)
)

const releaseSmokeFilter = "RUN=^TestAccCluster_AbsoluteClusterTypeCreates$$/^cluster$$"

var releaseMakeVariables = map[string]string{
	"live-preflight":                     "LIVE_CONFIRM TF_BIN",
	"upgrade-test-real":                  "UPGRADE_CLIS UPGRADE_REAL_CONFIRM UPGRADE_KEEP DIRS TESTACC_FLAGS TF_VAR_worker_counts TF_BIN",
	"testacc-real":                       "ACC_REAL_CONFIRM TESTACC_REAL_PARALLEL RUN TF_BIN",
	"live-storage":                       "LIVE_CONFIRM LIVE_KEEP TF_VAR_cluster_type_id TF_BIN",
	"real-api-check-hardware":            "REAL_API_KEEP REAL_API_BUILD_OFF TF_VAR_worker_counts TF_BIN",
	"testacc-pipeline-real":              "ACC_REAL_CONFIRM K0RDENT_API_VERSION ACC_REAL_PIPELINE_SCALE_PROBE ACC_REAL_PIPELINE_TIMING ACC_REAL_PIPELINE_CREATE_TIMEOUT ACC_REAL_PIPELINE_WAIT_SECONDS TESTACC_REAL_PARALLEL TESTACC_REAL_TIMEOUT TF_BIN RUN",
	"sweep":                              "SWEEP_CONFIRM SWEEP_REGION TF_BIN",
	"test-kind-upgrade":                  "UPGRADE_CLIS UPGRADE_KEEP DIRS TESTACC_FLAGS TF_BIN",
	"test-kind-pipeline":                 "RUN ACC_REAL_CONFIRM TF_BIN",
	"real-api-record-kind-release-check": "TF_BIN",
}

func releaseMakeArgs(args []string) ([]string, error) {
	if len(args) == 0 {
		return nil, errors.New("missing release Make target")
	}
	names, ok := releaseMakeVariables[args[0]]
	if !ok {
		return nil, fmt.Errorf("unsupported release Make target %q", args[0])
	}
	allowed := strings.Fields(names)
	for _, arg := range args[1:] {
		name, value, ok := strings.Cut(arg, "=")
		if !ok || !slices.Contains(allowed, name) || !releaseMakeValue(name, value) {
			return nil, fmt.Errorf("invalid %s Make variable %q", args[0], name)
		}
	}
	return append([]string{"-j1"}, args...), nil
}

func releaseMakeValue(name, value string) bool {
	switch name {
	case "TF_BIN", "UPGRADE_CLIS":
		return releaseCLIPath.MatchString(value)
	case "LIVE_CONFIRM", "UPGRADE_REAL_CONFIRM", "ACC_REAL_CONFIRM", "SWEEP_CONFIRM":
		// IPv6 hosts can contain brackets, including a port after the closing bracket.
		return value == "" || releaseConfirmHost.MatchString(value)
	case "SWEEP_REGION", "K0RDENT_API_VERSION", "TF_VAR_cluster_type_id":
		return releaseMakeAtom.MatchString(strings.TrimPrefix(value, "/"))
	case "ACC_REAL_PIPELINE_CREATE_TIMEOUT", "TESTACC_REAL_TIMEOUT":
		duration, err := time.ParseDuration(value)
		return err == nil && duration > 0
	case "ACC_REAL_PIPELINE_WAIT_SECONDS":
		return releaseWaitSeconds.MatchString(value)
	case "RUN":
		return name+"="+value == releaseSmokeFilter || releaseRunPattern.MatchString(value)
	case "UPGRADE_KEEP", "TESTACC_REAL_PARALLEL", "ACC_REAL_PIPELINE_TIMING":
		return value == "1"
	case "LIVE_KEEP", "REAL_API_KEEP", "ACC_REAL_PIPELINE_SCALE_PROBE":
		return value == "0"
	case "DIRS", "REAL_API_BUILD_OFF":
		return value == ""
	case "TESTACC_FLAGS":
		return name+"="+value == releaseUpgradeTestFlags
	case "TF_VAR_worker_counts":
		return value == "{}"
	default:
		return false
	}
}

func releaseMakeCommand(args []string) (*exec.Cmd, error) {
	argv, err := releaseMakeArgs(args)
	if err != nil {
		return nil, err
	}
	// #nosec G204 -- releaseMakeArgs allow-lists the target and its assignment names and checks each value against its grammar or exact literal. Pin checks the selected Make path is an absolute regular file.
	cmd := exec.Command("make", argv...)
	if err := execpath.Pin(cmd); err != nil {
		return nil, err
	}
	return cmd, nil
}

func (d *hardwareReleaseDriver) runMake(ctx context.Context, step releaseStep, args, pipeline []string) (err error) {
	cmd, err := releaseMakeCommand(args)
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(d.directory, hardwareLogPrefix(step)+"-*.log")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	fmt.Fprintf(d.report, "%s on %s. Log %s\n", args[0], step.CLI, file.Name())
	makeEnv := maps.Clone(d.do)
	for _, name := range []string{"MAKEFLAGS", "MFLAGS", "GNUMAKEFLAGS"} {
		delete(makeEnv, name)
	}
	cmd.Env = makeEnv.List()
	cmd.Stdout, cmd.Stderr = file, file
	if err := runHardwareProcess(ctx, cmd, hardwareInterruptGrace); err != nil {
		return err
	}
	switch step.Step {
	case stepUpgrade, stepSmoke:
		return d.verifyReleaseTestFile(step.Step, file, pipeline)
	}
	if isHardwarePipeline(step.Step) {
		return d.verifyReleaseTestFile(stepPipeline, file, pipeline)
	}
	return nil
}

func (d *hardwareReleaseDriver) verifyReleaseTestFile(stage string, file *os.File, pipeline []string) error {
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	return d.verifyReleaseTestLog(stage, file, pipeline)
}

type hardwareEvents struct {
	CollectedAt time.Time         `json:"collected_at"`
	Since       time.Time         `json:"since"`
	Events      []json.RawMessage `json:"events,omitempty"`
	Error       string            `json:"error,omitempty"`
}

func (d *hardwareReleaseDriver) recordEvents(step releaseStep) string {
	file, err := os.CreateTemp(d.directory, hardwareLogPrefix(step)+"-events-*.json")
	if err != nil {
		return "event file unavailable"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	now := time.Now().UTC()
	events := hardwareEvents{CollectedAt: now, Since: d.started}
	if events.Since.IsZero() || d.current != step {
		events.Since = now
	}
	items, err := realapi.KubernetesEvents(ctx, d.do.List(), d.do["REAL_API_KUBE_CONTEXT"])
	if err == nil {
		events.Events, err = recentHardwareEvents(items, events.Since, now)
	}
	if err != nil {
		events.Error = err.Error()
	}
	if err := errors.Join(json.NewEncoder(file).Encode(events), file.Close()); err != nil {
		return "event file could not be finished"
	}
	return filepath.Base(file.Name())
}

func recentHardwareEvents(items []json.RawMessage, since, until time.Time) ([]json.RawMessage, error) {
	var found []json.RawMessage
	for _, raw := range items {
		var clocks struct {
			Event  time.Time `json:"eventTime"`
			Last   time.Time `json:"lastTimestamp"`
			Series struct {
				Last time.Time `json:"lastObservedTime"`
			} `json:"series"`
			Metadata struct {
				Created time.Time `json:"creationTimestamp"`
			} `json:"metadata"`
		}
		if err := json.Unmarshal(raw, &clocks); err != nil {
			return nil, err
		}
		last := slices.MaxFunc([]time.Time{clocks.Event, clocks.Last, clocks.Series.Last, clocks.Metadata.Created}, time.Time.Compare)
		if !last.Before(since) && !last.After(until) {
			found = append(found, raw)
		}
	}
	return found, nil
}

func (d *hardwareReleaseDriver) tierDecision(step releaseStep) string {
	tier := hardwareTier(step)
	index := slices.Index(d.steps, step)
	if tier == 0 || index < 0 || (index+1 < len(d.steps) && hardwareTier(d.steps[index+1]) == tier) {
		return ""
	}
	var waiting []string
	for _, required := range d.steps {
		if t := hardwareTier(required); t == 0 || t > tier {
			continue
		}
		i := slices.IndexFunc(d.progress.Receipt.Steps, func(row releaseProofRow) bool { return row.releaseStep == required })
		if i < 0 {
			return fmt.Sprintf("Tier %d is incomplete. The journal shows which checks did not pass.", tier)
		}
		row := d.progress.Receipt.Steps[i]
		switch {
		case qualifiesForHardwareWait(row):
			waiting = append(waiting, stageName(required))
		case row.Status != proofPassed:
			return fmt.Sprintf("Tier %d is incomplete. The journal shows which checks did not pass.", tier)
		}
	}
	if len(waiting) > 0 {
		return "Tier 3 is waiting on hardware for " + strings.Join(waiting, ", ") + ". Use passing kind proof only after a release decision."
	}
	switch tier {
	case 1:
		return "The required pipeline and state upgrade passed on its pinned Terraform."
	case 2:
		return "Every required CLI passed hardware coverage."
	case 3:
		return "All hardware scenarios in the release roster passed. Cleanup is recorded separately."
	default:
		return ""
	}
}

func releasePipelineCases() ([]string, error) {
	doc, err := os.ReadFile("TESTING.md")
	if err != nil {
		return nil, err
	}
	cases, err := testmatrix.PipelineTests(string(doc))
	if err != nil {
		return nil, err
	}
	if err := validatePipelineGroups(cases); err != nil {
		return nil, err
	}
	cases = slices.DeleteFunc(cases, func(name string) bool {
		return name == testmatrix.PipelineUpgradeTest || name == testmatrix.PipelineEmptyStateRecoveryTest ||
			name == testmatrix.PipelineSharedClusterTest
	})
	cases = append(cases, failedCreateCases...)
	return append(cases, tokenScopeCases...), nil
}

const (
	pipelineFailedCreate = testmatrix.PipelineTestPrefix + "CreateFails"
	pipelineTokenScope   = testmatrix.PipelineTestPrefix + "CreateTokenChecksProjectAndRegion"
	pipelineScopeProject = "ACC_REAL_TOKEN_SCOPE_PROJECT"
)

func (d *hardwareReleaseDriver) verifyReleaseTestLog(stage string, log io.Reader, pipeline []string) error {
	required := map[string][]string{
		stepPipeline: pipeline,
		stepSmoke:    {"TestAccCluster_AbsoluteClusterTypeCreates/cluster"},
		stepUpgrade:  {testmatrix.PipelineUpgradeTest + "/walkthrough/cluster"},
	}[stage]
	if len(required) == 0 {
		return fmt.Errorf("no acceptance cases are defined for %s", stage)
	}
	passed := make(map[string]bool)
	lines := bufio.NewScanner(log)
	lines.Buffer(make([]byte, 64<<10), 4<<20)
	for lines.Scan() {
		line := strings.TrimSpace(lines.Text())
		if err := d.checkReleaseStageLine(stage, line); err != nil {
			return err
		}
		outcome, nameAndTime, ok := strings.Cut(line, ": ")
		name, _, _ := strings.Cut(nameAndTime, " ")
		switch {
		case ok && outcome == "--- SKIP" && requiredReleaseCase(name, required):
			return fmt.Errorf("required release case %s was skipped", name)
		case ok && outcome == "--- PASS":
			passed[name] = true
		}
	}
	if err := lines.Err(); err != nil {
		return fmt.Errorf("read %s test output: %w", stage, err)
	}
	for _, name := range required {
		if !passed[name] {
			return fmt.Errorf("%s did not report a passing result for %s", stage, name)
		}
	}
	return nil
}

func (d *hardwareReleaseDriver) checkReleaseStageLine(stage, line string) error {
	if stage == stepPipeline && strings.Contains(line, "landscape gap no-hosts: the scale back to zero is left out") {
		return errors.New("pipeline reported that scaling back to zero was left out")
	}
	if stage == stepUpgrade {
		if strings.Contains(line, "coverage not checked: DIRS runs only some directories") {
			return errors.New("upgrade ran only part of the walkthrough")
		}
		if strings.HasSuffix(line, realapi.UpgradeStorageSkip) {
			d.upgradeNote = realapi.UpgradeStorageSkip
		}
	}
	return nil
}

func requiredReleaseCase(name string, required []string) bool {
	return slices.ContainsFunc(required, func(test string) bool {
		return test == name || strings.HasPrefix(name, test+"/") || strings.HasPrefix(test, name+"/")
	})
}
