package main

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

const (
	hardwareInterruptGrace  = 45 * time.Second
	releaseUpgradeTestFlags = "TESTACC_FLAGS=-count=1 -timeout 24h -parallel 8 -v"
)

func (d *hardwareReleaseDriver) run(ctx context.Context, step releaseStep) error {
	d.current = step
	d.started = time.Now().UTC()
	if checksHardwareCapacity(step) {
		capacity, err := checkHardwareCapacity(ctx, d.do)
		if err != nil {
			return err
		}
		fmt.Fprintf(d.report, "Project quota headroom: %d nodes. Checked %d capacity pool(s).\n", capacity.QuotaHeadroom, len(capacity.Pools))
	}
	var command []string
	switch step.Step {
	case stepPreflight:
		command = []string{"live-preflight", "LIVE_CONFIRM=" + d.do["REAL_API_CONFIRM"]}
	case stepUpgrade:
		command = []string{"upgrade-test-real", "UPGRADE_CLIS=" + d.binary(step.CLI),
			"UPGRADE_REAL_CONFIRM=" + d.do["REAL_API_CONFIRM"], "UPGRADE_KEEP=1", "DIRS=", releaseUpgradeTestFlags}
	case stepPipeline:
		version, _, err := realapi.LandscapeAPIVersion(ctx)
		if err != nil {
			return err
		}
		command = []string{"testacc-pipeline-real", "ACC_REAL_CONFIRM=" + d.do["REAL_API_CONFIRM"],
			"K0RDENT_API_VERSION=" + version, "ACC_REAL_PIPELINE_SCALE_PROBE=0",
			"ACC_REAL_PIPELINE_CREATE_TIMEOUT=" + cmp.Or(d.do["ACC_REAL_PIPELINE_CREATE_TIMEOUT"], "2h"),
			"ACC_REAL_PIPELINE_WAIT_SECONDS=" + cmp.Or(d.do["ACC_REAL_PIPELINE_WAIT_SECONDS"], "7200"),
			"TESTACC_REAL_PARALLEL=1", "TESTACC_REAL_TIMEOUT=24h", "RUN=^TestAccPipeline"}
	case stepSmoke:
		command = []string{"testacc-real", "ACC_REAL_CONFIRM=" + d.do["REAL_API_CONFIRM"],
			"TESTACC_REAL_PARALLEL=1", "RUN=^TestAccCluster_AbsoluteClusterTypeCreates$$/^cluster$$"}
	case stepStorage:
		if err := checkHardwareStorage(ctx, d.do); err != nil {
			return err
		}
		command = []string{"live-storage", "LIVE_CONFIRM=" + d.do["REAL_API_CONFIRM"], "LIVE_KEEP=0"}
	case stepRest:
		if err := checkHardwareStorage(ctx, d.do); err != nil {
			return err
		}
		if err := checkHardwareWalkthroughSize(ctx, d.do); err != nil {
			return err
		}
		command = []string{"real-api-check-hardware", "REAL_API_KEEP=0", "REAL_API_BUILD_OFF=", "TF_VAR_worker_counts={}"}
	case stepSweep:
		command = []string{stepSweep, "SWEEP_CONFIRM=" + d.do["REAL_API_CONFIRM"],
			"SWEEP_REGION=" + d.do["K0RDENT_REGION"]}
	default:
		return fmt.Errorf("no hardware command for %s", step.Step)
	}
	return d.runMake(ctx, step, append(command, "TF_BIN="+d.binary(step.CLI)), d.pipeline)
}

func checksHardwareCapacity(step releaseStep) bool {
	switch step.Step {
	case stepPreflight, stepSmoke, stepRest:
		return true
	case stepPipeline:
		return hardwareTier(step) == 3
	default:
		return false
	}
}

func hardwareLogPrefix(step releaseStep) string {
	return step.Step + "-" + strings.ReplaceAll(step.CLI, "/", "-")
}

func (d *hardwareReleaseDriver) runMake(ctx context.Context, step releaseStep, args, pipeline []string) (err error) {
	file, err := os.CreateTemp(d.directory, hardwareLogPrefix(step)+"-*.log")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	fmt.Fprintf(d.report, "%s on %s. Log %s\n", args[0], step.CLI, file.Name())
	cmd := exec.Command("make", append([]string{"-j1"}, args...)...) //nolint:gosec // fixed release targets with validated inputs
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
	case stepUpgrade, stepSmoke, stepPipeline:
		return verifyReleaseTestFile(step.Step, file, pipeline)
	}
	return nil
}

func verifyReleaseTestFile(stage string, file *os.File, pipeline []string) error {
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	return verifyReleaseTestLog(stage, file, pipeline)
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
	cmd := exec.CommandContext(ctx, "kubectl", "--context", d.do["REAL_API_KUBE_CONTEXT"],
		"get", "events", "--all-namespaces", "-o", "json") //nolint:gosec // the operator's read-only events context
	cmd.Env = d.do.List()
	raw, err := cmd.Output()
	if err == nil {
		events.Events, err = recentHardwareEvents(raw, events.Since, now)
	}
	if err != nil {
		events.Error = err.Error()
	}
	if err := errors.Join(json.NewEncoder(file).Encode(events), file.Close()); err != nil {
		return "event file could not be finished"
	}
	return filepath.Base(file.Name())
}

func recentHardwareEvents(data []byte, since, until time.Time) ([]json.RawMessage, error) {
	var list struct {
		Items []json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, err
	}
	var found []json.RawMessage
	for _, raw := range list.Items {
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
	if !slices.Contains(cases, testmatrix.PipelineUpgradeTest) {
		return nil, errors.New("TESTING.md must list the prior-release workflow case")
	}
	cases = slices.DeleteFunc(cases, func(name string) bool { return name == testmatrix.PipelineUpgradeTest })
	return append(cases,
		pipelineFailedCreate+"/adopt-destroy", pipelineFailedCreate+"/replace-destroy",
		pipelineTokenScope+"/id", pipelineTokenScope+"/project", pipelineTokenScope+"/region"), nil
}

const (
	pipelineFailedCreate = testmatrix.PipelineTestPrefix + "CreateFails"
	pipelineTokenScope   = testmatrix.PipelineTestPrefix + "CreateTokenChecksProjectAndRegion"
	pipelineScopeProject = "ACC_REAL_TOKEN_SCOPE_PROJECT"
)

func requirePipelineScopeProject(e env) error {
	if project := e[pipelineScopeProject]; project == "" || project == e["K0RDENT_PROJECT"] {
		return fmt.Errorf("set %s to a second authorized project in the same region", pipelineScopeProject)
	}
	return nil
}

func verifyReleaseTestLog(stage string, log io.Reader, pipeline []string) error {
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
		if stage == stepPipeline && strings.Contains(line, "landscape gap no-hosts: the scale back to zero is left out") {
			return errors.New("pipeline reported that scaling back to zero was left out")
		}
		if stage == stepUpgrade && strings.Contains(line, "coverage not checked: DIRS runs only some directories") {
			return errors.New("upgrade ran only part of the walkthrough")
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

func requiredReleaseCase(name string, required []string) bool {
	return slices.ContainsFunc(required, func(test string) bool {
		return test == name || strings.HasPrefix(name, test+"/") || strings.HasPrefix(test, name+"/")
	})
}
