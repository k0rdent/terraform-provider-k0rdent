package main

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

func TestPriorityHardwareScheduleProducesOrderedReceipt(t *testing.T) {
	t.Parallel()
	const second, tofu = "terraform/1.17.2", "tofu/1.13.11"
	want := []releaseStep{
		{hardwareTerraform, "preflight"}, {hardwareTerraform, "upgrade"}, {second, "networks"},
		{hardwareTerraform, "pipeline-core"}, {hardwareTerraform, "pipeline-shared"},
		{hardwareTerraform, "pipeline-recovery"}, {hardwareTerraform, "pipeline-tokens"},
		{hardwareTerraform, "pipeline-scale"}, {tofu, "upgrade-walkthroughs"}, {second, "storage"}, {tofu, "rest"},
		{hardwareTerraform, "pipeline-early-deletes"},
		{hardwareTerraform, "sweep"},
	}
	run := &scriptedRun{}
	if err := run.start(t, "", nil); err != nil {
		t.Fatal(err)
	}
	var got []releaseStep
	for _, row := range run.rows {
		got = append(got, row.releaseStep)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("receipt steps = %v, want %v", got, want)
	}
	if err := verifyHardwareReceiptOrder(run.rows, want); err != nil {
		t.Fatal(err)
	}
	run.rows[1], run.rows[3] = run.rows[3], run.rows[1]
	if err := verifyHardwareReceiptOrder(run.rows, want); err == nil {
		t.Fatal("accepted the core workflow before the upgrade")
	}
}

func TestHardwarePipelineRejectsAnUngroupedCase(t *testing.T) {
	files, globErr := filepath.Glob("../../acceptance/*_test.go")
	if globErr != nil {
		t.Fatal(globErr)
	}
	var names []string
	fset := token.NewFileSet()
	for _, file := range files {
		parsed, err := parser.ParseFile(fset, file, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range parsed.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil && strings.HasPrefix(fn.Name.Name, "TestAccPipeline_") {
				names = append(names, fn.Name.Name)
			}
		}
	}
	if err := validatePipelineGroups(names); err != nil {
		t.Fatalf("acceptance tests do not match their groups: %v", err)
	}
	doc := readFile(t, "../../../TESTING.md")
	const header = "| Workflow step | Acceptance test |\n| --- | --- |\n"
	const unassigned = "TestAccPipeline_UngroupedCase"
	edited := strings.Replace(string(doc), header, header+"| Newly indexed case | `"+unassigned+"` |\n", 1)
	if string(doc) == edited {
		t.Fatal("fixture could not find the pipeline index")
	}
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "TESTING.md"), []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	_, err := releasePipelineCases()
	if err == nil || !strings.Contains(err.Error(), unassigned) {
		t.Fatalf("the unassigned pipeline case was accepted: %v", err)
	}
}

// TestRequestedWorkflowStaysOnOneVersionAndTheOthersCreateClusters checks that
// hardwareTerraform runs the full workflow. Each other CLI version tests the
// shared cluster and creates and destroys a separate cluster.
func TestRequestedWorkflowStaysOnOneVersionAndTheOthersCreateClusters(t *testing.T) {
	t.Parallel()
	clis, err := parseReleaseCLIs(proofWorkflowFixture)
	if err != nil {
		t.Fatal(err)
	}
	on := map[string]string{}
	for _, step := range hardwareReleaseSteps(clis) {
		on[step.Step] = step.CLI
		for _, test := range hardwareStepTests(step.Step) {
			on[test] = step.CLI
		}
	}
	for _, name := range append(testmatrix.RequestedTests(), stepUpgrade, pipelineTestPrefix+"AdoptBeforeDestroy", testmatrix.PipelineNewClusterTest) {
		if on[name] != hardwareTerraform {
			t.Errorf("%s runs on %q, want %s", name, on[name], hardwareTerraform)
		}
	}
	for _, check := range []string{testmatrix.SharedRefusedVersion, testmatrix.SharedWrongToken, testmatrix.SharedMissingToken, testmatrix.SharedAbsoluteType} {
		if !slices.Contains(testmatrix.NewClusterChecks(nil), testmatrix.PipelineNewClusterTest+"/"+check) {
			t.Errorf("the shared cluster no longer checks %s", check)
		}
	}
	d := hardwareReleaseDriver{clis: clis, cliDir: "/clis"}
	others := env{testmatrix.OtherCLIsEnv: strings.Join(d.otherCLIs(hardwareTerraform), " ")}
	for _, cli := range clis {
		label := strings.Replace(cli, "/", "_", 1)
		for test, check := range map[string]string{testmatrix.PipelineNewClusterTest: "existing-cluster-on-", testmatrix.PipelineEarlyDeleteTest: "create-and-destroy-on-"} {
			if want := cli != hardwareTerraform; slices.Contains(requiredPipelineChecks(test, others), test+"/"+check+label) != want {
				t.Errorf("the release requires %s%s = %t, want %t", check, label, !want, want)
			}
		}
	}
	if got := hardwareReleaseSteps([]string{hardwareTerraform}); got[len(got)-3] != (releaseStep{hardwareTerraform, stepRest}) {
		t.Errorf("with one version, rest is %v", got[len(got)-3])
	}
}

func TestHardwareStepRunsEachOfItsCases(t *testing.T) {
	for step, names := range map[string][]string{
		stepPipelineRecovery: {"RecoverAfterRunnerLoss", "RetryWhileCreating", "RetryAfterCreationSettles"},
	} {
		t.Run(step, func(t *testing.T) { checkStepSelectors(t, step, names) })
	}
}

func checkStepSelectors(t *testing.T, name string, names []string) {
	t.Helper()
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "selectors")
	var passLog strings.Builder
	var selectors []string
	for _, name := range names {
		fmt.Fprintf(&passLog, "--- PASS: TestAccPipeline_%s (0.1s)\n", name)
		selectors = append(selectors, "RUN=^TestAccPipeline_"+strings.Replace(name, "/", `\z/^`, 1)+`\z`)
	}
	stub := "#!/bin/sh\nfor arg do\n  case \"$arg\" in RUN=*) printf '%s\\n' \"$arg\" >> \"$RECORD_ARGS\";; esac\ndone\nprintf '%s' \"$PASS_LOG\"\n"
	if err := os.WriteFile(filepath.Join(dir, "make"), []byte(stub), 0o700); err != nil {
		t.Fatal(err)
	}
	driver := hardwarePlatformDriver(t, 3, 0)
	path := dir + string(os.PathListSeparator) + os.Getenv("PATH")
	t.Setenv("PATH", path)
	t.Setenv("REAL_API_KUBE_CONTEXT", "")
	t.Setenv("REAL_API_VERSION", "v1.3.1")
	driver.do["PATH"] = path
	driver.do["REAL_API_CONFIRM"] = "hardware.invalid"
	driver.do["RECORD_ARGS"] = argsFile
	driver.do["PASS_LOG"] = passLog.String()
	step := releaseStep{CLI: hardwareTerraform, Step: name}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := runHardwareStep(ctx, driver, step); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled pipeline returned %v, want context.Canceled", err)
	}
	if _, err := os.Stat(argsFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cancelled pipeline should leave no selectors, stat returned %v", err)
	}

	if _, err := runHardwareStep(t.Context(), driver, step); err != nil {
		t.Fatal(err)
	}
	got := strings.Split(strings.TrimSpace(string(readFile(t, argsFile))), "\n")
	slices.Sort(got)
	slices.Sort(selectors)
	if !slices.Equal(got, selectors) {
		t.Errorf("%s selectors = %v, want %v", name, got, selectors)
	}
	driver.progress.Cases = nil
	first := "TestAccPipeline_" + names[0]
	driver.do["PASS_LOG"] = strings.TrimPrefix(passLog.String(), "--- PASS: "+first+" (0.1s)\n")
	_, err := runHardwareStep(t.Context(), driver, step)
	if err == nil || !strings.Contains(err.Error(), "did not report a passing result for "+first) {
		t.Fatalf("%s passed without its first required case: %v", name, err)
	}
}
