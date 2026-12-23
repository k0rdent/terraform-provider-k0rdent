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
)

func TestPriorityHardwareScheduleProducesOrderedReceipt(t *testing.T) {
	t.Parallel()
	const otherCLI = "tofu/1.13.11"
	want := []releaseStep{
		{hardwareTerraform, "preflight"}, {hardwareTerraform, "pipeline-core"},
		{hardwareTerraform, "upgrade"}, {hardwareTerraform, "pipeline-recovery"},
		{hardwareTerraform, "pipeline-scale"}, {hardwareTerraform, "pipeline-tokens"},
		{otherCLI, "smoke"}, {otherCLI, "pipeline"},
		{hardwareTerraform, "storage"}, {hardwareTerraform, "rest"}, {hardwareTerraform, "sweep"},
	}
	steps := hardwareReleaseSteps([]string{hardwareTerraform, otherCLI})
	var rows []releaseProofRow
	err := runHardwareRelease(t.Context(), steps, nil, "", func(context.Context, releaseStep) error {
		return nil
	}, func(row releaseProofRow, _ error) error {
		rows = append(rows, row)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var got []releaseStep
	for _, row := range rows {
		got = append(got, row.releaseStep)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("receipt steps = %v, want %v", got, want)
	}
	if err := verifyHardwareReceiptOrder(rows, steps); err != nil {
		t.Fatal(err)
	}
	rows[1], rows[2] = rows[2], rows[1]
	if err := verifyHardwareReceiptOrder(rows, steps); err == nil {
		t.Fatal("accepted upgrade before the core workflow")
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

func TestHardwareRecoveryRunsItsCaseListInOrder(t *testing.T) {
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "selectors")
	names := []string{
		"RecoverAfterRunnerLoss", "RetryWhileCreating", "RetryAfterCreationSettles",
		"KilledUpdate", "UnansweredWrite", "DeleteWhileCreating",
	}
	var passLog strings.Builder
	var selectors []string
	for _, name := range names {
		fmt.Fprintf(&passLog, "--- PASS: TestAccPipeline_%s (0.1s)\n", name)
		selectors = append(selectors, "RUN=^TestAccPipeline_"+name+`\z`)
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
	step := releaseStep{CLI: hardwareTerraform, Step: "pipeline-recovery"}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := driver.run(ctx, step); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled recovery pipeline returned %v, want context.Canceled", err)
	}
	if _, err := os.Stat(argsFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cancelled pipeline should leave no selectors, stat returned %v", err)
	}

	if err := driver.run(t.Context(), step); err != nil {
		t.Fatal(err)
	}
	if got := strings.Split(strings.TrimSpace(string(readFile(t, argsFile))), "\n"); !slices.Equal(got, selectors) {
		t.Errorf("recovery selectors = %v, want %v", got, selectors)
	}
	driver.do["PASS_LOG"] = strings.TrimPrefix(passLog.String(), "--- PASS: TestAccPipeline_RecoverAfterRunnerLoss (0.1s)\n")
	err := driver.run(t.Context(), step)
	if err == nil || !strings.Contains(err.Error(), "did not report a passing result for TestAccPipeline_RecoverAfterRunnerLoss") {
		t.Fatalf("recovery passed without its first required case: %v", err)
	}
}
