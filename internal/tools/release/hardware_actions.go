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
	"strconv"
	"strings"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/execpath"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/poolcapacity"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

const (
	hardwareInterruptGrace   = 45 * time.Second
	targetSmokeReal          = "testacc-real"
	targetPipelineReal       = "testacc-pipeline-real"
	targetPipelineKind       = "test-kind-pipeline"
	targetSharedKindPipeline = "testacc-kind"
	targetKindRecord         = "real-api-record-kind-release-check"
	releaseUpgradeTestFlags  = "TESTACC_FLAGS=-count=1 -timeout 24h -parallel 8 -v"
)

// cases lists what a step still has to run and the nodes each case holds at its
// peak, read from the live cluster type. A case runs on its own copy of the
// driver, since others run beside it.
func (d *hardwareReleaseDriver) cases(ctx context.Context, step releaseStep) ([]hardwareCase, error) {
	if tests := hardwareStepTests(step.Step); len(tests) != 0 {
		return d.pipelineCases(ctx, step, tests)
	}
	if step.Step == stepNetworks {
		return d.networkCases(step), nil
	}
	machines := machineCounts{}
	nodes, err := d.stepNodes(ctx, step.Step, machines)
	if err != nil {
		return nil, err
	}
	job := *d
	job.do = maps.Clone(d.do)
	if step.Step == stepRest || step.Step == stepUpgradeWalkthroughs {
		job.do[realapi.WalkthroughServerReceipts] = "1"
	}
	if step.Step == stepRest {
		// The lifecycle run plans its own pools within the server budget assigned at
		// admission.
		job.do[hardwareNodeBudget] = strconv.FormatInt(nodes, 10)
	}
	name := step.Step
	if name == stepPreflight {
		// The preflight checks the largest need of the steps after it.
		name = stepRest
	}
	peak := nodes
	c := hardwareCase{name: name, nodes: nodes, machines: machines, cluster: hardwareClusterName(step), run: func(ctx context.Context) (string, error) {
		if fitErr := d.stillFits(ctx, step.Step, peak); fitErr != nil {
			return "", fitErr
		}
		stepErr := job.runStep(ctx, step)
		return job.caseNote, stepErr
	}}
	// Run storage last so a stuck cleanup can't delay the other cases in this pool.
	c.runsLast = step.Step == stepStorage
	if isUpgradeStep(step.Step) {
		c.machines, c.growth = machineCounts{}, machineCounts{}
		if c.nodes, c.peak, err = d.upgradePhases(ctx, step.Step, c.machines, c.growth); err != nil {
			return nil, err
		}
		peak = c.most()
	}
	if err := job.openDesk(&c); err != nil {
		return nil, err
	}
	return []hardwareCase{c}, nil
}

// networkCases creates networks, subnets, and security groups with this build
// and checks those created by the previous release. These checks can run
// without waiting for servers.
func (d *hardwareReleaseDriver) networkCases(step releaseStep) []hardwareCase {
	upgrade, fresh := *d, *d
	return slices.DeleteFunc([]hardwareCase{
		{name: networksOfTheUpgrade, cluster: upgradeClusterName(step), run: func(ctx context.Context) (string, error) {
			return "", upgrade.runHardwareUpgrade(ctx, step)
		}},
		{name: networksOfThisBuild, run: func(ctx context.Context) (string, error) {
			return "", fresh.runMake(ctx, step, []string{targetRestReal, "REAL_API_KEEP=0", "REAL_API_BUILD_OFF=" + buildNeedsServers,
				"TF_VAR_worker_counts={}", terraformBinaryArgument + fresh.binary(step.CLI)}, nil)
		}},
	}, func(c hardwareCase) bool { return slices.Contains(d.progress.Cases[stageName(step)], c.name) })
}

const (
	networksOfTheUpgrade = "networks-from-the-previous-release"
	networksOfThisBuild  = "networks-from-this-build"
	targetRestReal       = "real-api-check-hardware"

	// buildNeedsServers are the parts of the full example that hold a server, or
	// that belong to one that does.
	buildNeedsServers = "cluster vpc_security_groups instance_group file_store vpc_peering"
)

func (d *hardwareReleaseDriver) capacity(ctx context.Context, busy bool) (hardwareCapacity, error) {
	var capacity hardwareCapacity
	var err error
	if d.measured != nil && d.do[poolcapacity.SourceSetting] == "" {
		capacity, err = *d.measured, d.shortage
	} else {
		capacity, err = d.readCapacity(ctx)
	}
	d.measured = nil
	if busy || err != nil {
		return capacity, err
	}
	if d.do[poolcapacity.SourceSetting] != "" {
		fmt.Fprintf(d.report, "Release budget: %d reserved Machines, %d free.\n", capacity.Budget, capacity.Pools[0].Free)
		return capacity, nil
	}
	fmt.Fprintf(d.report, "Quota headroom: %d nodes, by the %s's quota. Release budget: %d nodes. Checked %d capacity pool(s).\n",
		*capacity.QuotaHeadroom, capacity.QuotaScope, capacity.Budget, len(capacity.Pools))
	return capacity, nil
}

func (d *hardwareReleaseDriver) passed(step releaseStep, name string) error {
	if err := d.checkSource(); err != nil {
		return err
	}
	if d.progressMu != nil {
		d.progressMu.Lock()
		defer d.progressMu.Unlock()
	}
	stage := stageName(step)
	if d.progress.Cases == nil {
		d.progress.Cases = map[string][]string{}
	}
	d.progress.Cases[stage] = append(d.progress.Cases[stage], name)
	return writeHardwareJSON(filepath.Join(d.directory, hardwareProgressFile), d.progress)
}

func (d *hardwareReleaseDriver) sweep(ctx context.Context, step releaseStep) error {
	return d.runMake(ctx, step, []string{stepSweep, "SWEEP_CONFIRM=" + d.do["REAL_API_CONFIRM"],
		"SWEEP_REGION=" + d.do["K0RDENT_REGION"], terraformBinaryArgument + d.binary(step.CLI)}, nil)
}

// recordWhatIsThere names the objects that already have a test's name, so the
// sweep at the end leaves them alone.
func (d *hardwareReleaseDriver) recordWhatIsThere(ctx context.Context) error {
	step := releaseStep{hardwareTerraform, stepSweep}
	err := d.runMake(ctx, step, []string{stepSweep, "SWEEP_CONFIRM=" + d.do["REAL_API_CONFIRM"],
		"SWEEP_REGION=" + d.do["K0RDENT_REGION"], "SWEEP_SNAPSHOT=1", terraformBinaryArgument + d.binary(step.CLI)}, nil)
	if err != nil {
		return fmt.Errorf("list what's there before the run: %w", err)
	}
	return nil
}

func (d *hardwareReleaseDriver) runStep(ctx context.Context, step releaseStep) error {
	if isUpgradeStep(step.Step) {
		return d.runHardwareUpgrade(ctx, step)
	}
	var command []string
	switch step.Step {
	case stepPreflight:
		command = []string{"live-preflight", "LIVE_CONFIRM=" + d.do["REAL_API_CONFIRM"]}
	case stepSmoke:
		command = []string{targetSmokeReal, "ACC_REAL_CONFIRM=" + d.do["REAL_API_CONFIRM"],
			"TESTACC_REAL_PARALLEL=1", releaseSmokeFilter}
	case stepStorage:
		if err := d.checkStorage(ctx); err != nil {
			return err
		}
		command = []string{"live-storage", "LIVE_CONFIRM=" + d.do["REAL_API_CONFIRM"], "LIVE_KEEP=0",
			"TF_VAR_cluster_type_id=" + hardwareStorageType(d.do)}
	case stepRest:
		d.do[realapi.HardwareVersionUpgrade] = "1"
		command = []string{targetRestReal, "REAL_API_KEEP=0", "REAL_API_BUILD_OFF=", "TF_VAR_worker_counts={}"}
	default:
		return fmt.Errorf("no hardware command for %s", step.Step)
	}
	return d.runMake(ctx, step, append(command, terraformBinaryArgument+d.binary(step.CLI)), nil)
}

// hardwareClusterName is what a step calls its cluster when it always uses the
// same name. The upgrade tests name theirs after the CLI, without its version.
func hardwareClusterName(step releaseStep) string {
	switch {
	case isUpgradeStep(step.Step):
		return upgradeClusterName(step)
	case step.Step == stepSmoke:
		return stepSmoke
	default:
		return ""
	}
}

func upgradeClusterName(step releaseStep) string {
	engine, _, _ := strings.Cut(step.CLI, "/")
	return "upgrade-" + engine
}

func hardwareLogPrefix(step releaseStep) string {
	return strings.ReplaceAll(step.Step+"-"+step.CLI, "/", "-")
}

var (
	releaseFlags       = regexp.MustCompile(`^-count=1 -timeout [1-9][0-9]*h -parallel 8 -v$`)
	releaseCLIPath     = regexp.MustCompile(`^/[A-Za-z0-9_./+-]+$`)
	releaseMakeAtom    = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.:/+-]*$`)
	releaseRunPattern  = regexp.MustCompile(`^\^(TestAcc[A-Za-z0-9_]+\\z(/\^[A-Za-z0-9_-]+\\z)?|\(TestAcc[A-Za-z0-9_]+(\|TestAcc[A-Za-z0-9_]+)*\)\\z)$`)
	releaseConfirmHost = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9.-]*|\[[A-Fa-f0-9:]+\])(:[0-9]+)?$`)
	releaseWaitSeconds = regexp.MustCompile(`^[0-9]+$`)
)

const terraformBinary = "TF_BIN"

const releaseSmokeFilter = "RUN=^TestAccCluster_AbsoluteClusterTypeCreates$$/^cluster$$"

var releaseMakeVariables = map[string]string{
	"live-preflight":          "LIVE_CONFIRM TF_BIN",
	targetUpgradeReal:         "UPGRADE_CLIS UPGRADE_REAL_CONFIRM UPGRADE_KEEP UPGRADE_RUN DIRS UPGRADE_EXCEPT UPGRADE_ONE_FULL PREVIOUS TESTACC_FLAGS TF_VAR_worker_counts TF_BIN",
	targetSmokeReal:           "ACC_REAL_CONFIRM TESTACC_REAL_PARALLEL RUN TF_BIN",
	"live-storage":            "LIVE_CONFIRM LIVE_KEEP TF_VAR_cluster_type_id TF_BIN",
	targetFakeDrift:           "TF_BIN RUN_ID",
	"real-api-check-hardware": "REAL_API_KEEP REAL_API_BUILD_OFF TF_VAR_worker_counts TF_BIN",
	targetPipelineReal:        "ACC_REAL_CONFIRM ACC_REAL_PIPELINE_TIMING ACC_REAL_PIPELINE_CREATE_TIMEOUT ACC_REAL_PIPELINE_WAIT_SECONDS ACC_REAL_PIPELINE_QUOTA_WAIT ACC_REAL_PIPELINE_ANSWER_WAIT ACC_REAL_PIPELINE_REFUSAL_WAIT TESTACC_REAL_PARALLEL TESTACC_REAL_TIMEOUT TF_BIN RUN",
	"sweep":                   "SWEEP_CONFIRM SWEEP_REGION SWEEP_SNAPSHOT TF_BIN",
	targetUpgradeKind:         "UPGRADE_CLIS UPGRADE_KEEP UPGRADE_RUN DIRS UPGRADE_EXCEPT TESTACC_FLAGS TF_BIN",
	targetPipelineKind:        "RUN ACC_REAL_CONFIRM TF_BIN",
	targetSharedKindPipeline:  "RUN ACC_REAL_CONFIRM TF_BIN",
	targetKindRecord:          terraformBinary,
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

// releaseMakeLiterals lists the allowed values for each variable with a fixed
// set of choices.
var releaseMakeLiterals = map[string][]string{
	"UPGRADE_KEEP":             {"1"},
	"TESTACC_REAL_PARALLEL":    {"1"},
	"ACC_REAL_PIPELINE_TIMING": {"1"},
	"LIVE_KEEP":                {"0"},
	"REAL_API_KEEP":            {"0"},
	"REAL_API_BUILD_OFF":       {"", buildNeedsServers},
	"DIRS":                     {"", upgradeCluster, upgradeNetwork},
	"UPGRADE_EXCEPT":           {"", upgradeCluster, upgradeElsewhere},
	"UPGRADE_ONE_FULL":         {"", "1"},
	"SWEEP_SNAPSHOT":           {"1"},
	"UPGRADE_RUN":              {"", testmatrix.PipelineUpgradeTest, testmatrix.PipelineUpgradeScaleTest, testmatrix.PipelineOldClusterTest},
	"TF_VAR_worker_counts":     {"{}"},
}

func releaseMakeValue(name, value string) bool {
	switch name {
	case terraformBinary, "UPGRADE_CLIS":
		return releaseCLIPath.MatchString(value)
	case "LIVE_CONFIRM", "UPGRADE_REAL_CONFIRM", "ACC_REAL_CONFIRM", "SWEEP_CONFIRM":
		// IPv6 hosts can contain brackets, including a port after the closing bracket.
		return value == "" || releaseConfirmHost.MatchString(value)
	case "SWEEP_REGION", "TF_VAR_cluster_type_id":
		return releaseMakeAtom.MatchString(strings.TrimPrefix(value, "/"))
	case "ACC_REAL_PIPELINE_CREATE_TIMEOUT", "TESTACC_REAL_TIMEOUT", pipelineQuotaWait, pipelineAnswerWait, pipelineRefusalWait:
		duration, err := time.ParseDuration(value)
		return err == nil && duration > 0
	case "ACC_REAL_PIPELINE_WAIT_SECONDS":
		return releaseWaitSeconds.MatchString(value)
	case "RUN":
		return name+"="+value == releaseSmokeFilter || releaseRunPattern.MatchString(value)
	case "RUN_ID":
		return realapi.ValidHardwareRunID(value)
	case "PREVIOUS":
		return semver.MatchString(value)
	case "TESTACC_FLAGS":
		return releaseFlags.MatchString(value)
	default:
		return slices.Contains(releaseMakeLiterals[name], value)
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
	for _, name := range []string{"MAKEFLAGS", "MFLAGS", "GNUMAKEFLAGS", "SWEEP_SNAPSHOT"} {
		delete(makeEnv, name)
	}
	if args[0] != targetUpgradeKind && args[0] != targetPipelineKind && args[0] != targetSharedKindPipeline && args[0] != targetKindRecord {
		if err := applyHardwareTimeout(makeEnv); err != nil {
			return err
		}
	}
	cmd.Env = makeEnv.List()
	cmd.Stdout, cmd.Stderr = file, file
	runErr := d.runChild(ctx, cmd, step, file.Name())
	if err := d.checkSource(); err != nil {
		return err
	}
	if runErr != nil {
		return d.failedCommand(ctx, step, file, runErr)
	}
	if args[0] == targetFakeDrift {
		return nil
	}
	if step.Step == stepRest {
		return d.verifyRest(ctx, file)
	}
	if stage := releaseLogStage(step, args[0]); stage != "" {
		return d.verifyReleaseTestFile(stage, file, pipeline)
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

func (d *hardwareReleaseDriver) recordEvents(step releaseStep, started time.Time) string {
	file, err := os.CreateTemp(d.directory, hardwareLogPrefix(step)+"-events-*.json")
	if err != nil {
		return "event file unavailable"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	now := time.Now().UTC()
	events := hardwareEvents{CollectedAt: now, Since: started.UTC()}
	if started.IsZero() {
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

// tierDecision records the tier results determined by row. Because steps can
// finish out of order, the last passing step can complete two consecutive
// tiers.
func (d *hardwareReleaseDriver) tierDecision(row releaseProofRow) string {
	tier := hardwareTier(row.releaseStep)
	switch {
	case tier == 0 || row.Step == stepPreflight || row.Status == proofSkipped:
		return ""
	case row.Status != proofPassed && !qualifiesForHardwareWait(row):
		return fmt.Sprintf("Tier %d is incomplete. The journal shows which checks did not pass.", tier)
	}
	var settled []string
	for _, next := range []int{1, 3} {
		if decision := d.completedTier(next); next >= tier && decision != "" {
			settled = append(settled, decision)
		}
	}
	return strings.Join(settled, " ")
}

// completedTier says how tier ended, or "" while a step up to it has no result
// that lets a release go on.
func (d *hardwareReleaseDriver) completedTier(tier int) string {
	var waiting []string
	requiredSteps, err := withUpgradeStorage(d.progress.Receipt.Steps, d.steps)
	if err != nil {
		return ""
	}
	for _, required := range requiredSteps {
		if t := hardwareTier(required); t == 0 || t > tier {
			continue
		}
		i := slices.IndexFunc(d.progress.Receipt.Steps, func(row releaseProofRow) bool { return row.releaseStep == required })
		switch {
		case i < 0 || required.Step == stepRest && !d.progress.Receipt.Steps[i].restProven():
			return ""
		case qualifiesForHardwareWait(d.progress.Receipt.Steps[i]):
			waiting = append(waiting, stageName(required))
		case d.progress.Receipt.Steps[i].Status != proofPassed:
			return ""
		}
	}
	switch {
	case len(waiting) > 0:
		return "Tier 3 is waiting on hardware for " + strings.Join(waiting, ", ") + ". Use passing kind proof only after a release decision."
	case tier == 1:
		return "The required pipeline and state upgrade passed."
	default:
		return "Every required hardware step passed. Cleanup is recorded separately."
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
		return name == testmatrix.PipelineUpgradeTest || name == testmatrix.PipelineUpgradeScaleTest ||
			name == testmatrix.PipelineEmptyStateRecoveryTest ||
			// Kind runs separate tests for the scenarios combined here.
			name == testmatrix.PipelineNewClusterTest || name == testmatrix.PipelineEarlyDeleteTest || name == testmatrix.PipelineOldClusterTest
	})
	cases = append(cases, failedCreateCases...)
	cases = append(cases, testmatrix.SharedClusterChecks()...)
	cases = append(cases, testmatrix.ReusedNameChecks()...)
	return append(cases, tokenScopeCases...), nil
}

const (
	pipelineFailedCreate = testmatrix.PipelineTestPrefix + "CreateFails"
	pipelineTokenScope   = testmatrix.PipelineTestPrefix + "CreateTokenChecksProjectAndRegion"
	pipelineScopeProject = "ACC_REAL_TOKEN_SCOPE_PROJECT"
)

func (d *hardwareReleaseDriver) verifyReleaseTestLog(stage string, log io.Reader, pipeline []string) error {
	required := upgradeReleaseCases[upgradeStage(stage)]
	switch stage {
	case stepPipeline:
		required = pipeline
	case stepSmoke:
		required = []string{"TestAccCluster_AbsoluteClusterTypeCreates/cluster"}
	}
	if len(required) == 0 {
		return fmt.Errorf("no acceptance cases are defined for %s", stage)
	}
	passed := make(map[string]bool)
	lines := bufio.NewScanner(log)
	lines.Buffer(make([]byte, 64<<10), 4<<20)
	for lines.Scan() {
		line := strings.TrimSpace(lines.Text())
		if err := d.checkReleaseTestLine(stage, line, required, passed); err != nil {
			return err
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

func (d *hardwareReleaseDriver) checkReleaseTestLine(stage, line string, required []string, passed map[string]bool) error {
	if err := d.checkReleaseStageLine(stage, line); err != nil {
		return err
	}
	outcome, nameAndTime, ok := strings.Cut(line, ": ")
	name, _, _ := strings.Cut(nameAndTime, " ")
	switch {
	case ok && outcome == "--- SKIP" && d.leftToKind(name):
		passed[name] = true // the receipt names it, and the proof needs kind's pass
	case ok && outcome == "--- SKIP" && requiredStageCase(stage, name, required):
		return fmt.Errorf("required release case %s was skipped", name)
	case ok && outcome == "--- PASS":
		passed[name] = true
	}
	return nil
}

func (d *hardwareReleaseDriver) checkReleaseStageLine(stage, line string) error {
	if stage == stepPipeline && strings.Contains(line, "landscape gap no-hosts: the scale back to zero is left out") {
		return errors.New("pipeline reported that scaling back to zero was left out")
	}
	if stage != stepUpgradeWalkthroughs && stage != stageKindUpgrade {
		return nil
	}
	// The steps that run one directory leave the coverage check to these.
	if strings.Contains(line, testmatrix.UpgradePartialRun) {
		return errors.New("upgrade ran only part of the walkthrough")
	}
	if strings.HasSuffix(line, realapi.UpgradeStorageSkip) {
		d.caseNote = realapi.UpgradeStorageSkip
	}
	return nil
}

func requiredStageCase(stage, name string, required []string) bool {
	return requiredReleaseCase(name, required) || stage == stepUpgradeWalkthroughs && strings.HasPrefix(name, testmatrix.PipelineUpgradeTest+"/walkthrough/")
}

func requiredReleaseCase(name string, required []string) bool {
	return slices.ContainsFunc(required, func(test string) bool {
		return test == name || strings.HasPrefix(name, test+"/") || strings.HasPrefix(test, name+"/")
	})
}

const restPoolPrefix = "real/full-everything-pool-"

func (d *hardwareReleaseDriver) verifyRest(ctx context.Context, file *os.File) error {
	growth := proofFailed
	drift, runID, driftErr := restComparison(file)
	shown, shownErr := d.growthShown(ctx, file)
	cleared, clearedErr := loggedClearedTaint(file)
	upgrade, upgradeErr := loggedClusterTypeUpgrade(file)
	defer func() {
		d.caseNote = strings.Join([]string{growth, drift, runID, cleared, shown}, " ") + "\n" + upgrade
	}()
	driftErr = errors.Join(driftErr, shownErr, clearedErr)
	if driftErr != nil {
		return driftErr
	}
	if drift != proofPassed {
		fmt.Fprintf(d.report, "rest: %v. The recordings are kept, and rest itself doesn't need to run again.\n", errFakeDriftUnproven)
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	required := map[string]bool{"create-state": true, "create-nodes": true, "update-apply": true,
		"update-replan": true, "update-state": true, "update-nodes": true, "grow-apply": true,
		"grow-replan": true, "grow-state": true, "grow-nodes": true, strings.TrimPrefix(testmatrix.HardwarePoolGrowth, restPoolPrefix): true, "node-local": true, clearedTaintResult: true}
	if err := readPoolResults(file, required); err != nil {
		return err
	}
	if (len(required) == 0 || len(required) == 1 && required["node-local"]) && shown != "" {
		growth = proofPassed
	}
	if len(required) == 0 && shown == "" {
		return errors.New("rest doesn't say from which size its worker pool grew")
	}
	if len(required) != 0 {
		return fmt.Errorf("%w: rest lacks hardware pool results for %v", errHardwareCapacityInsufficient, slices.Sorted(maps.Keys(required)))
	}
	if err := verifyFullWalkthrough(file); err != nil {
		return err
	}
	return upgradeErr
}

func verifyFullWalkthrough(file io.ReadSeeker) error {
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	required := map[string]bool{
		"real/" + realapi.HardwareCatalogProof: true,
		"real/" + realapi.HardwarePeeringProof: true,
	}
	lines := bufio.NewScanner(file)
	lines.Buffer(make([]byte, 64<<10), 4<<20)
	for lines.Scan() {
		fields := strings.Fields(lines.Text())
		if len(fields) >= 2 && required[fields[1]] && fields[0] == "PASS" {
			delete(required, fields[1])
		}
	}
	if err := lines.Err(); err != nil {
		return err
	}
	if len(required) != 0 {
		return fmt.Errorf("rest lacks hardware proof for %v", slices.Sorted(maps.Keys(required)))
	}
	return nil
}

func readPoolResults(file io.Reader, required map[string]bool) error {
	lines := bufio.NewScanner(file)
	lines.Buffer(make([]byte, 64<<10), 4<<20)
	for lines.Scan() {
		fields := strings.Fields(lines.Text())
		if len(fields) < 2 {
			continue
		}
		if fields[0] == "SKIP" && fields[1] == "pool" {
			return fmt.Errorf("%w: %s", errHardwareCapacityInsufficient, strings.TrimSpace(lines.Text()))
		}
		if step, ok := strings.CutPrefix(fields[1], restPoolPrefix); ok {
			switch fields[0] {
			case "PASS":
				delete(required, step)
			case realapi.PlatformResult:
				if step == clearedTaintResult {
					delete(required, step)
				}
			case "SKIP", "FAIL":
				return fmt.Errorf("rest did not pass %s", fields[1])
			}
		}
	}
	return lines.Err()
}
