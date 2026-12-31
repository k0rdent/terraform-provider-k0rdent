package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/hardwareturn"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

// rehearsalCLIs turns the rehearsal on. It lists the paths of every pinned CLI,
// the requested one first.
const rehearsalCLIs = "HARDWARE_REHEARSAL_CLIS"

// rehearsal runs the required set as the release does, each test against a fake
// of its own. It has the scheduler, the server requests, the gate, and the log
// checks of a real run, and no landscape. The steps outside the acceptance
// suite run against the stand-in that hardware mode is tested with.
type rehearsal struct {
	t      *testing.T
	binary string
	stand  string // the tests of hardware mode
	clis   []string
	driver hardwareReleaseDriver
}

// rehearsedStep is what a step's tests need in their environment.
func rehearsedStep(step string) map[string]string {
	switch step {
	case stepUpgrade:
		return map[string]string{"DIRS": upgradeCluster}
	case stepNetworks:
		return map[string]string{"DIRS": upgradeNetwork}
	case stepUpgradeWalkthroughs:
		return map[string]string{"UPGRADE_EXCEPT": upgradeElsewhere + " cluster-own-project", "UPGRADE_ONE_FULL": "1"}
	}
	return nil
}

func (r *rehearsal) cases(_ context.Context, step releaseStep) ([]hardwareCase, error) {
	var cases []hardwareCase
	add := func(name, test string, nodes, peak int64, extra map[string]string, required []string) error {
		c := hardwareCase{name: name, nodes: nodes, peak: peak}
		job := hardwareReleaseDriver{directory: r.t.TempDir()}
		if err := job.openDesk(&c); err != nil {
			return err
		}
		c.run = func(ctx context.Context) (string, error) {
			return "", r.run(ctx, step, test, c, extra, required)
		}
		cases = append(cases, c)
		return nil
	}
	switch step.Step {
	case stepPreflight:
		return []hardwareCase{{name: step.Step, run: func(context.Context) (string, error) { return "", nil }}}, nil
	case stepStorage:
		return []hardwareCase{r.standIn(step, step.Step, "separate_storage", 2)}, nil
	case stepRest:
		return []hardwareCase{r.standIn(step, step.Step, "passes", 3)}, nil
	case stepUpgrade:
		err := add(step.Step, testmatrix.PipelineOldClusterTest, 1, 2, rehearsedStep(step.Step), upgradeReleaseCases[step.Step])
		return cases, err
	case stepNetworks:
		err := add(networksOfTheUpgrade, testmatrix.PipelineUpgradeTest, 0, 0, rehearsedStep(step.Step), upgradeReleaseCases[step.Step])
		return append(cases, r.standIn(step, networksOfThisBuild, "networks_only", 0)), err
	case stepUpgradeWalkthroughs:
		err := add(step.Step, testmatrix.PipelineUpgradeTest, 1, 3, rehearsedStep(step.Step), upgradeReleaseCases[step.Step])
		return cases, err
	}
	for _, test := range hardwareStepTests(step.Step) {
		nodes, err := hardwareTestNodes(fixturePools(1), env{"ACC_REAL_WORKER_POOL": "workers"}, test)
		if err != nil {
			return nil, err
		}
		peak, extra := nodes, map[string]string{}
		if test == testmatrix.PipelineNewClusterTest {
			nodes--
		}
		if usesOtherCLIs(test) {
			extra[testmatrix.OtherCLIsEnv] = strings.Join(r.clis[1:], " ")
		}
		if err := add(test, test, nodes, peak, extra, requiredPipelineChecks(test, extra)); err != nil {
			return nil, err
		}
	}
	return cases, nil
}

// standIn is a step that runs hardware mode or the storage check.
func (r *rehearsal) standIn(step releaseStep, name, scenario string, nodes int64) hardwareCase {
	return hardwareCase{name: name, nodes: nodes, run: func(ctx context.Context) (string, error) {
		test := "TestHardwareAgainstAStandIn"
		log := filepath.Join(os.Getenv("HARDWARE_REHEARSAL_LOGS"), step.Step+"-"+name+".log")
		cmd := exec.CommandContext(ctx, r.stand, "-test.v", "-test.count=1", "-test.timeout=30m", "-test.run=^"+test+"$/^"+scenario+"$")
		cmd.Dir, cmd.Env = "../../realapi", append(os.Environ(), "REAL_API_HARDWARE_TEST=1", "TF_BIN="+r.clis[0])
		out, err := cmd.CombinedOutput()
		if err = errors.Join(err, os.WriteFile(log, out, 0o600)); err != nil {
			return "", fmt.Errorf("%s: %w. Log %s", name, err, log)
		}
		if !strings.Contains(string(out), "--- PASS: "+test+"/"+scenario+" (") {
			return "", fmt.Errorf("%s didn't run. Log %s", name, log)
		}
		return fixtureNote(step.Step), nil
	}}
}

func (r *rehearsal) run(ctx context.Context, step releaseStep, test string, c hardwareCase, extra map[string]string, required []string) error {
	log := filepath.Join(os.Getenv("HARDWARE_REHEARSAL_LOGS"), strings.ReplaceAll(step.Step+"-"+c.name, "/", "-")+".log")
	file, err := os.Create(log)
	if err != nil {
		return err
	}
	defer file.Close()
	cmd := exec.CommandContext(ctx, r.binary, "-test.v", "-test.count=1", "-test.timeout=20m", "-test.run=^"+test+"$")
	cmd.Dir = "../../acceptance"
	environment := map[string]string{"TF_ACC": "1", "TF_ACC_TERRAFORM_PATH": r.clis[0], "UPGRADE_TEST": "1", "PREVIOUS": "0.1.0",
		"K0RDENT_API_VERSION": "v1.3.2-rc.2", hardwareturn.DirEnv: c.desk.Dir}
	maps.Copy(environment, extra)
	cmd.Env = os.Environ()
	for _, name := range slices.Sorted(maps.Keys(environment)) {
		cmd.Env = append(cmd.Env, name+"="+environment[name])
	}
	cmd.Stdout, cmd.Stderr = file, file
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s: %w. Log %s", test, err, log)
	}
	stage := step.Step
	if len(hardwareStepTests(stage)) != 0 {
		stage = stepPipeline
	}
	return r.driver.verifyReleaseTestFile(stage, file, required)
}

func (r *rehearsal) capacity(context.Context, bool) (hardwareCapacity, error) {
	return hardwareCapacity{Budget: 3, Pools: []hardwarePoolCapacity{{Required: 3, Free: 3}}}, nil
}

func (*rehearsal) usage(context.Context) (projectUsage, error) { return nothingUsed(), nil }

func (*rehearsal) passed(releaseStep, string) error         { return nil }
func (*rehearsal) sweep(context.Context, releaseStep) error { return nil }

// TestRehearseTheHardwareRun is the whole required set on the local fake.
func TestRehearseTheHardwareRun(t *testing.T) {
	clis := strings.Fields(os.Getenv(rehearsalCLIs))
	if len(clis) == 0 {
		t.Skipf("not run: %s names the pinned CLIs, and HARDWARE_REHEARSAL_LOGS a directory for the logs", rehearsalCLIs)
	}
	binary := filepath.Join(t.TempDir(), "acceptance.test")
	build := exec.Command("go", "test", "-c", "-tags=testmatrix", "-o", binary, "../../acceptance")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	stand := filepath.Join(t.TempDir(), "realapi.test")
	if out, err := exec.Command("go", "test", "-c", "-o", stand, "../../realapi").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	r := &rehearsal{t: t, binary: binary, stand: stand, clis: clis}
	kept := hardwareReleaseDriver{steps: fixtureHardwareSteps()}
	report := &heldReport{}
	run := hardwareRun{runner: r, report: report, journal: func(row releaseProofRow, cause error) error {
		t.Logf("%s %s %v", row.Step, row.Status, cause)
		kept.keepRow(row)
		return nil
	}}
	if err := run.schedule(t.Context(), kept.steps, ""); err != nil {
		t.Error(err)
	}
	if err := verifyHardwareReceipt(releaseReceipt{CapacitySource: fixtureCapacitySource, Steps: kept.progress.Receipt.Steps}, kept.steps, "", "", false); err != nil {
		t.Error(err)
	}
	t.Logf("%s", report.String())
	if report.most != 3 {
		t.Errorf("the run held up to %d servers, want 3 and no more", report.most)
	}
}

// heldReport keeps the runner's report and the most servers it named.
type heldReport struct {
	strings.Builder
	most int
}

func (r *heldReport) Write(p []byte) (int, error) {
	var held, limit int
	if _, after, ok := strings.Cut(string(p), ", and "); ok {
		if _, err := fmt.Sscanf(after, "%d of %d", &held, &limit); err == nil {
			r.most = max(r.most, held)
		}
	}
	return r.Builder.Write(p)
}
