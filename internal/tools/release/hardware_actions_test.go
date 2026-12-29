package main

import (
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

func TestReleaseMakeArguments(t *testing.T) {
	t.Parallel()
	args := []string{"testacc-pipeline-real", "TF_BIN=/tools/terraform", "ACC_REAL_CONFIRM=[::1]:443",
		"ACC_REAL_PIPELINE_CREATE_TIMEOUT=2h30m", "ACC_REAL_PIPELINE_WAIT_SECONDS=100", "RUN=^TestAccPipeline_Volume\\z"}
	got, err := releaseMakeArgs(args)
	if err != nil || !slices.Equal(got, append([]string{"-j1"}, args...)) {
		t.Fatalf("releaseMakeArgs = %q, %v", got, err)
	}
	for _, bad := range [][]string{
		{"clean"}, {"sweep", "RUN=^TestAccExample\\z"}, {"sweep", "SWEEP_REGION=r;echo"},
		{"live-preflight", "TF_BIN=./terraform"}, {"testacc-real", "RUN=^'example"},
		{"test-kind-upgrade", "TESTACC_FLAGS=-count=1 -run=."}, {"sweep", "SWEEP_CONFIRM=bad host"},
	} {
		if _, err := releaseMakeArgs(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestReleaseMakeVariablesTakeOnlyTheirValues(t *testing.T) {
	t.Parallel()
	upgradeRun := []string{"", testmatrix.PipelineUpgradeTest, testmatrix.PipelineUpgradeScaleTest}
	for _, tc := range []struct {
		target, name string
		values       []string
	}{
		{targetUpgradeReal, "UPGRADE_KEEP", []string{"1"}},
		{targetUpgradeReal, "UPGRADE_RUN", upgradeRun},
		{targetUpgradeReal, "DIRS", []string{"", upgradeCluster}},
		{targetUpgradeReal, "UPGRADE_EXCEPT", []string{"", upgradeCluster}},
		{targetUpgradeReal, "PREVIOUS", []string{"v0.2.0"}},
		{targetUpgradeReal, "TF_VAR_worker_counts", []string{"{}"}},
		{targetSmokeReal, "TESTACC_REAL_PARALLEL", []string{"1"}},
		{targetPipelineReal, "ACC_REAL_PIPELINE_TIMING", []string{"1"}},
		{targetPipelineReal, "ACC_REAL_PIPELINE_SCALE_PROBE", []string{"0"}},
		{"live-storage", "LIVE_KEEP", []string{"0"}},
		{"real-api-check-hardware", "REAL_API_KEEP", []string{"0"}},
		{"real-api-check-hardware", "REAL_API_BUILD_OFF", []string{""}},
	} {
		for _, value := range append([]string{"", "0", "1", "{}", "full", "x;echo"}, tc.values...) {
			_, err := releaseMakeArgs([]string{tc.target, tc.name + "=" + value})
			if accepted := err == nil; accepted != slices.Contains(tc.values, value) {
				t.Errorf("%s=%q accepted: %v", tc.name, value, accepted)
			}
		}
	}
}

// settingsLeftOut lists settings the acceptance tests read but the release
// runner intentionally omits. Add each new setting to the runner or document
// the reason for omitting it here.
var settingsLeftOut = map[string]string{
	"ACC_REAL_ADDRESS_POOL":               "for a landscape whose pool has another name",
	"ACC_REAL_CONTROL_PLANE_POOL":         "for a cluster type whose pool has another name",
	"ACC_REAL_GAPS":                       "a release leaves nothing out",
	"ACC_REAL_KEEP_LOG":                   "for a person who looks into one test",
	"ACC_REAL_ORGANIZATION":               "for tests outside the release",
	"ACC_REAL_OTHER_PROJECT":              "for tests outside the release",
	"ACC_REAL_OTHER_REGION":               "for tests outside the release",
	"ACC_REAL_TOKEN_SCOPE_USE_ORG":        "kind only",
	"ACC_REAL_PIPELINE_KIND_CAPACITY_URL": "kind only",
	"ACC_REAL_PIPELINE_SCALE_CLUSTER_ID":  "for a cluster that a person made",
	"ACC_REAL_PIPELINE_SHORT_TIMEOUT":     "the tests' default is part of what they check",
}

var testSetting = regexp.MustCompile(`"(ACC_REAL_[A-Z_]+)"`)

// TestTheRunnerKnowsEverySettingOfTheTests checks for settings the release
// runner could silently ignore. It also checks that the runner can pass every
// wait setting to the tests.
func TestTheRunnerKnowsEverySettingOfTheTests(t *testing.T) {
	t.Parallel()
	read := settingsIn(t, "../../acceptance", true)
	if len(read) < 10 {
		t.Fatalf("found only the settings %v, so this shows nothing", read)
	}
	known, passed := settingsIn(t, ".", false), strings.Fields(releaseMakeVariables[targetPipelineReal])
	for name := range read {
		if strings.HasSuffix(name, "_WAIT") && !slices.Contains(passed, name) {
			t.Errorf("the runner can't pass %s to the tests", name)
		}
		if !known[name] && !slices.Contains(passed, name) && settingsLeftOut[name] == "" {
			t.Errorf("the acceptance tests read %s, and the release runner doesn't know it", name)
		}
	}
}

// settingsIn finds the settings that the tests of a directory, or its other
// files, name in quotes.
func settingsIn(t *testing.T, dir string, tests bool) map[string]bool {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") != tests {
			continue
		}
		for _, match := range testSetting.FindAllStringSubmatch(string(readFile(t, file)), -1) {
			names[match[1]] = true
		}
	}
	return names
}

func TestTheRunnerPassesTheTestsWaits(t *testing.T) {
	d, _ := evidenceDriver(t)
	t.Setenv("REAL_API_KUBE_CONTEXT", "")
	t.Setenv("REAL_API_VERSION", "v1.3.2")
	evidenceMake(t, d, "#!/bin/sh\necho \"$*\" >$RELEASE_PROOF_DIR/args\n")
	run := func() (string, error) {
		err := d.runPipelineTest(t.Context(), coreStep, pipelineTestPrefix+"AdoptBeforeDestroy")
		return string(readFile(t, d.directory+"/args")), err
	}
	if args, err := run(); err == nil || strings.Contains(args, pipelineAnswerWait) || strings.Contains(args, pipelineRefusalWait) {
		t.Errorf("without a setting the tests got %q, %v", args, err)
	}
	d.do[pipelineAnswerWait], d.do[pipelineRefusalWait] = "40m", "3h"
	if args, err := run(); err == nil || !strings.Contains(args, pipelineAnswerWait+"=40m") || !strings.Contains(args, pipelineRefusalWait+"=3h") {
		t.Errorf("the tests got %q, %v", args, err)
	}
	d.do[pipelineAnswerWait] = "soon"
	if _, err := run(); err == nil || !strings.Contains(err.Error(), pipelineAnswerWait) {
		t.Errorf("an answer wait of %q returned %v", "soon", err)
	}
}
