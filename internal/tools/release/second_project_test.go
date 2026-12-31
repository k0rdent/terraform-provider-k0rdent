package main

import (
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

const (
	hardwareSecondProjectCheck = testmatrix.PipelineNewClusterTest + "/" + testmatrix.SharedScopeProject
	sharedSecondProjectCheck   = testmatrix.PipelineSharedClusterTest + "/" + testmatrix.SharedScopeProject
	tokenSecondProjectCheck    = pipelineTokenScope + "/project"
)

// kindProvesSecondProject are the receipts of a hardware run without a second
// project and of the kind run that has its two checks.
func kindProvesSecondProject() (kind, hardware proofRecordFixture) {
	kind, hardware = proofFixtures()
	both := []string{tokenSecondProjectCheck, sharedSecondProjectCheck}
	kind.APIVersion, hardware.APIVersion, hardware.ProvenOnKind = "v1.3.3", "v1.3.3", both
	for _, step := range kind.Steps {
		if step.Step == stepPipeline {
			kind.SecondProject = append(kind.SecondProject, releaseStep{step.CLI, tokenSecondProjectCheck}, releaseStep{step.CLI, sharedSecondProjectCheck})
		}
	}
	return kind, hardware
}

func TestReleaseProofTakesTheSecondProjectChecksFromKind(t *testing.T) {
	t.Parallel()
	lose := func(kind *proofRecordFixture, lost releaseStep) {
		kind.SecondProject = slices.DeleteFunc(kind.SecondProject, func(s releaseStep) bool { return s == lost })
	}
	for _, tc := range []struct {
		name string
		edit func(kind, hardware *proofRecordFixture)
		want string
	}{
		{"both on kind", func(_, _ *proofRecordFixture) {}, ""},
		{"nothing left to kind", func(kind, hardware *proofRecordFixture) {
			*kind, *hardware = proofFixtures()
		}, ""},
		{"no kind result", func(kind, _ *proofRecordFixture) { kind.SecondProject = nil }, "didn't pass " + tokenSecondProjectCheck},
		{"one kind result on one CLI", func(kind, _ *proofRecordFixture) {
			lose(kind, releaseStep{"tofu/1.13.11", sharedSecondProjectCheck})
		}, "tofu/1.13.11 didn't pass " + sharedSecondProjectCheck},
		{"kind pipeline failed", func(kind, _ *proofRecordFixture) { kind.Steps[2].Status = proofFailed }, "has status"},
		{"kind ran another tree", func(kind, _ *proofRecordFixture) { kind.Commit = strings.Repeat("1", 40) }, "kind receipt is for commit"},
		{"kind ran another API version", func(kind, _ *proofRecordFixture) { kind.APIVersion = "v1.3.2" }, `kind receipt is for API "v1.3.2"`},
		{"no API version on either", func(kind, hardware *proofRecordFixture) { kind.APIVersion, hardware.APIVersion = "", "" }, "API"},
		{"a third check", func(_, hardware *proofRecordFixture) {
			hardware.ProvenOnKind = append(slices.Clone(hardware.ProvenOnKind), testmatrix.PipelineSharedClusterTest+"/"+testmatrix.SharedScopeRegion)
		}, "only these checks"},
		{"another check in place of one", func(_, hardware *proofRecordFixture) {
			hardware.ProvenOnKind = []string{tokenSecondProjectCheck, testmatrix.PipelineSharedClusterTest + "/" + testmatrix.SharedWrongToken}
		}, "only these checks"},
		{"one check missing", func(_, hardware *proofRecordFixture) { hardware.ProvenOnKind = hardware.ProvenOnKind[:1] }, "only these checks"},
		{"kind leaves checks to itself", func(kind, _ *proofRecordFixture) { kind.ProvenOnKind = []string{tokenSecondProjectCheck} }, "kind receipts cannot"},
		{"the hardware step still has to pass", func(_, hardware *proofRecordFixture) {
			hardware.Steps[slices.IndexFunc(hardware.Steps, func(s proofStepFixture) bool { return s.Step == stepPipelineShared })].Status = proofFailed
		}, "pipeline-shared has status"},
		{"hardware claims a kind result", func(_, hardware *proofRecordFixture) {
			hardware.SecondProject = []releaseStep{{hardwareTerraform, tokenSecondProjectCheck}}
		}, "hardware receipt cannot"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			kind, hardware := kindProvesSecondProject()
			tc.edit(&kind, &hardware)
			code, text := proveRelease(t, proofWorkflowFixture, kind, hardware)
			if (code == 0) != (tc.want == "") || !strings.Contains(text, tc.want) {
				t.Fatalf("exit %d, want %q in:\n%s", code, tc.want, text)
			}
			named := strings.Contains(text, "## Checks proven on kind") && strings.Contains(text, "    "+tokenSecondProjectCheck+"\n") &&
				strings.Contains(text, "    "+sharedSecondProjectCheck+"\n") && strings.Contains(text, "v1.3.3")
			if code == 0 && named != (len(hardware.ProvenOnKind) != 0) {
				t.Errorf("the release notes name the two checks = %t:\n%s", named, text)
			}
		})
	}
}

func TestTheSecondProjectSettingIsExplicit(t *testing.T) {
	t.Chdir("../../..")
	tree := testGit(t, ".", "rev-parse", "HEAD^{tree}")
	both := []string{tokenSecondProjectCheck, sharedSecondProjectCheck}
	for _, tc := range []struct {
		name, setting, project, environment, says string
		want                                      []string
	}{
		{"unset", "", "", proofHardware, "", nil},
		{"unset with a project", "", "second", proofHardware, "", nil},
		{"left to kind", "kind", "", proofHardware, "", both},
		{"the kind run itself", "kind", "", "kind", "", nil},
		{"another value", "1", "", proofHardware, secondProjectSetting, nil},
		{"with a project after all", "kind", "second", proofHardware, pipelineScopeProject, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := newReleaseReceipt(env{secondProjectSetting: tc.setting, pipelineScopeProject: tc.project}, tc.environment, tree)
			if err != nil && strings.Contains(err.Error(), ".go-release-version") {
				t.Skip("needs the release Go version")
			}
			if (err == nil) != (tc.says == "") || err != nil && !strings.Contains(err.Error(), tc.says) || !slices.Equal(r.ProvenOnKind, tc.want) {
				t.Fatalf("receipt names %v, %v, want %v and %q", r.ProvenOnKind, err, tc.want, tc.says)
			}
		})
	}
	endpoint := &url.URL{Scheme: "https", Host: "api.example.com"}
	if hardwareScope(env{}, endpoint) == hardwareScope(env{secondProjectSetting: "kind"}, endpoint) {
		t.Error("a resumed run can change the setting")
	}
	d := hardwareReleaseDriver{do: env{"K0RDENT_PROJECT": "main"}, report: io.Discard, progress: hardwareProgress{Receipt: releaseReceipt{ProvenOnKind: both}}}
	if err := d.prepareScopeProject(t.Context(), false); err != nil || d.scopeProject != nil {
		t.Errorf("the run still wants a second project: %v, %v", d.scopeProject, err)
	}
}

// Only the check that needs a second project may be skipped, and only by a run
// whose receipt says so. Its line has to be in the log.
func TestHardwareLeavesOutOnlyTheSecondProjectCheck(t *testing.T) {
	t.Setenv("REAL_API_KUBE_CONTEXT", "")
	t.Setenv("REAL_API_VERSION", "v1.4.0-dev.10")
	both := []string{tokenSecondProjectCheck, sharedSecondProjectCheck}
	for _, tc := range []struct {
		name             string
		onKind           []string
		skipped, dropped string
		passes           bool
	}{
		{"as today", nil, "", "", true},
		{"skipped without the setting", nil, hardwareSecondProjectCheck, "", false},
		{"left to kind", both, hardwareSecondProjectCheck, "", true},
		{"not in the log", both, "", hardwareSecondProjectCheck, false},
		{"another check skipped", both, testmatrix.PipelineNewClusterTest + "/" + testmatrix.SharedScopeRegion, "", false},
		{"another check dropped", both, "", testmatrix.PipelineNewClusterTest + "/" + testmatrix.SharedScopeID, false},
		{"the whole test skipped", both, testmatrix.PipelineNewClusterTest, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := hardwarePlatformDriver(t, 3, 0)
			d.progress.Receipt.ProvenOnKind = tc.onKind
			stub := "#!/bin/sh\ncat <<'END'\n"
			for _, name := range requiredPipelineChecks(testmatrix.PipelineNewClusterTest, d.do) {
				switch name {
				case tc.dropped:
				case tc.skipped:
					stub += "    --- SKIP: " + name + " (0.0s)\n"
				default:
					stub += "    --- PASS: " + name + " (0.1s)\n"
				}
			}
			if err := os.WriteFile(filepath.Join(d.directory, "make"), []byte(stub+"END\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			if _, err := runHardwareStep(t.Context(), d, fixtureStep(stepPipelineShared)); (err == nil) != tc.passes {
				t.Errorf("the step returned %v, want a pass = %t", err, tc.passes)
			}
		})
	}
}

func TestExtraTestsLeaveTheSecondProjectCheckToKind(t *testing.T) {
	t.Parallel()
	required := requiredPipelineChecks(testmatrix.PipelineSharedClusterTest, nil)
	var log strings.Builder
	for _, name := range required {
		result := "PASS"
		if name == sharedSecondProjectCheck {
			result = "SKIP"
		}
		fmt.Fprintf(&log, "--- %s: %s (0.1s)\n", result, name)
	}
	for _, onKind := range [][]string{nil, testmatrix.SecondProjectChecks()} {
		d := hardwareReleaseDriver{progress: hardwareProgress{Receipt: releaseReceipt{ProvenOnKind: onKind}}}
		if err := d.verifyReleaseTestLog(stepPipeline, strings.NewReader(log.String()), required); (err == nil) != (onKind != nil) {
			t.Errorf("with %v left to kind: %v", onKind, err)
		}
	}
}

func TestTheKindReceiptNamesTheSecondProjectChecks(t *testing.T) {
	t.Chdir("../../..")
	cases, err := releasePipelineCases()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		cases []string
		want  []string
	}{
		{"both required", cases, []string{tokenSecondProjectCheck, sharedSecondProjectCheck}},
		{"one no longer runs", slices.DeleteFunc(slices.Clone(cases), func(c string) bool { return c == sharedSecondProjectCheck }), []string{tokenSecondProjectCheck}},
	} {
		if got := provenSecondProjectChecks(tc.cases); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}
