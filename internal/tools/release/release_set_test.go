package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/hardwareset"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
)

const (
	readSource   = "internal/provider/cluster_refresh.go"
	kindSource   = "internal/provider/webhook_identity.go"
	schemaRecord = "internal/provider/testdata/registered-schemas.json"
)

// releasedSequence is a checkout where v0.2.0 is out with a full hardware run.
func releasedSequence(t *testing.T) releaseSequence {
	t.Helper()
	s := newReleaseSequence(t)
	s.write(t, "ci/real-api/paths", "fake fake.txt\ncode main.go\ncode go.mod\ncode internal\n")
	s.write(t, "CHANGELOG.md", "## 0.2.0 (December 28, 2026)\n")
	for _, path := range []string{"go.mod", readSource, kindSource, schemaRecord} {
		s.write(t, path, "v0.2.0\n")
	}
	s.commit(t, "Provider source of v0.2.0")
	s.run(t)
	s.commit(t, "Records of v0.2.0")
	testGit(t, s.dir, "tag", "v0.2.0")
	return s
}

// change commits the next release's source.
func (s *releaseSequence) change(t *testing.T, version string, paths ...string) {
	t.Helper()
	s.proof = t.TempDir()
	s.write(t, "CHANGELOG.md", "## "+version+" (December 29, 2026)\n\n## 0.2.0 (December 28, 2026)\n")
	for _, path := range paths {
		s.write(t, path, version+"\n")
	}
	s.commit(t, "Provider source of "+version)
}

func stepNames(steps []releaseStep) []string {
	var names []string
	for _, step := range steps {
		names = append(names, step.Step)
	}
	return names
}

func fixtureSteps(t *testing.T) []releaseStep {
	t.Helper()
	clis, err := parseReleaseCLIs(proofWorkflowFixture)
	if err != nil {
		t.Fatal(err)
	}
	return hardwareReleaseSteps(clis)
}

func TestEveryReleaseRunsEveryHardwareStep(t *testing.T) {
	every := fixtureSteps(t)
	for name, path := range map[string]string{"security": "go.mod", "patch": kindSource} {
		t.Run(name, func(t *testing.T) {
			s := releasedSequence(t)
			s.change(t, "0.2.1", path)
			for _, chosen := range []hardwareset.Type{hardwareset.Type(name), hardwareset.Patch, hardwareset.Minor, ""} {
				planned, err := planHardwareSet(s.dir, "HEAD", "v0.2.1", chosen)
				if err != nil {
					t.Fatal(err)
				}
				if got := planned.steps(every, nil); !slices.Equal(got, every) || len(planned.NotRun) != 0 {
					t.Errorf("%s=%s runs %v and leaves out %v", releaseTypeOption, chosen, stepNames(got), planned.NotRun)
				}
				if report := planned.report(); !strings.Contains(report, "It runs every required hardware step.") {
					t.Errorf("%s=%s reports\n%s", releaseTypeOption, chosen, report)
				}
				s.set = &planned
			}
			if code, output, records := s.proveNext(t, "v0.2.1", s.set); code != 0 || records != nil {
				t.Errorf("the full set returned %d and %v\n%s", code, records, output)
			}
		})
	}
}

// The receipt is what a run of the smaller set would write.
func TestReceiptThatLeavesOutAStepIsRefused(t *testing.T) {
	for name, path := range map[string]string{"security": "go.mod", "patch": kindSource} {
		for claimed, want := range map[hardwareset.Type]string{
			hardwareset.Type(name): "leaves out other steps",
			hardwareset.Minor:      "leaves out other steps",
			hardwareset.Major:      "leaves out other steps",
			"":                     "missing required step",
		} {
			t.Run(name+" as "+string(claimed), func(t *testing.T) {
				s := releasedSequence(t)
				s.change(t, "0.2.1", path)
				s.set = smallerSet(t, s)
				s.run(t)
				if claimed == "" {
					s.claim(t, nil)
				} else {
					s.set.Type = claimed
					s.claim(t, s.set)
				}
				s.commit(t, "Records of v0.2.1")
				code, output, records := s.dispatchAs(t, "v0.2.1")
				if code != 1 || !strings.Contains(output, want) {
					t.Errorf("returned %d, want a refusal with %q\n%s", code, want, output)
				}
				if records == nil {
					t.Error("the hardware record of v0.2.0 still covers this release")
				}
			})
		}
	}
}

// smallerSet plans v0.2.1 with smaller sets allowed for that plan alone.
func smallerSet(t *testing.T, s releaseSequence) *hardwareSet {
	t.Helper()
	var planned hardwareSet
	t.Run("plan", func(t *testing.T) {
		hardwareset.AllowSmallerSets(t)
		var err error
		if planned, err = planHardwareSet(s.dir, "HEAD", "v0.2.1", ""); err != nil {
			t.Fatal(err)
		}
	})
	if len(planned.NotRun) == 0 {
		t.Fatal("the smaller set leaves out nothing")
	}
	return &planned
}

func TestEachReleaseTypeRunsItsSteps(t *testing.T) {
	hardwareset.AllowSmallerSets(t)
	smallest := []string{"preflight", "upgrade", "pipeline-shared", "pipeline-early-deletes", "sweep"}
	every := stepNames(fixtureSteps(t))
	afterScale := slices.Index(every, "upgrade-walkthroughs") + 1
	for name, tc := range map[string]struct {
		version string
		paths   []string
		chosen  hardwareset.Type
		want    hardwareset.Type
		steps   []string
		status  string
	}{
		"security":           {"0.2.1", []string{"go.mod"}, "", "security", smallest, stepLeftOut},
		"patch":              {"0.2.1", []string{kindSource}, "", "patch", smallest, stepCarried},
		"patch of reading":   {"0.2.1", []string{readSource}, "", "patch", []string{"preflight", "upgrade", "pipeline-shared", "upgrade-walkthroughs", "pipeline-early-deletes", "sweep"}, stepCarried},
		"schema":             {"0.2.1", []string{schemaRecord}, "", "minor", every, ""},
		"minor":              {"0.3.0", []string{"go.mod"}, "", "minor", every, ""},
		"major":              {"1.0.0", []string{"go.mod"}, "", "major", slices.Insert(slices.Clone(every), afterScale, "upgrade-from-v0.1.9"), ""},
		"a stricter choice":  {"0.2.1", []string{"go.mod"}, "minor", "minor", every, ""},
		"the same choice":    {"0.2.1", []string{"go.mod"}, "security", "security", smallest, stepLeftOut},
		"a stricter patch":   {"0.2.1", []string{"go.mod"}, "patch", "patch", smallest, stepLeftOut},
		"no earlier release": {"0.0.9", []string{"go.mod"}, "", "minor", every, ""},
	} {
		t.Run(name, func(t *testing.T) {
			s := releasedSequence(t)
			s.change(t, tc.version, tc.paths...)
			set, err := planHardwareSet(s.dir, "HEAD", "v"+tc.version, tc.chosen)
			if err != nil {
				t.Fatal(err)
			}
			if got := stepNames(set.steps(fixtureSteps(t), []string{"v0.1.9"})); set.Type != tc.want || !slices.Equal(got, tc.steps) {
				t.Errorf("a %s release runs %v, want %s with %v", set.Type, got, tc.want, tc.steps)
			}
			report := set.report()
			for _, step := range set.NotRun {
				if step.Status != tc.status || !strings.Contains(report, step.Status) || !strings.Contains(report, step.Step+" ") || !strings.Contains(report, step.Reason) {
					t.Errorf("the report lists %+v, want it %s\n%s", step, tc.status, report)
				}
			}
			if !strings.Contains(report, "Release type: "+string(tc.want)+", because ") {
				t.Errorf("the report doesn't name the type\n%s", report)
			}
			if tc.status == "" && !strings.Contains(report, "It runs every required hardware step.") {
				t.Errorf("the report of a full set is\n%s", report)
			}
		})
	}
}

func TestNobodyCanChooseASmallerSet(t *testing.T) {
	s := releasedSequence(t)
	s.change(t, "0.2.1", schemaRecord)
	for _, chosen := range []hardwareset.Type{hardwareset.Security, hardwareset.Patch} {
		if _, err := planHardwareSet(s.dir, "HEAD", "v0.2.1", chosen); err == nil || !strings.Contains(err.Error(), schemaRecord) {
			t.Errorf("a %s release with a schema change returned %v", chosen, err)
		}
	}
	d := &hardwareReleaseDriver{do: env{releaseTypeOption: "patch"}, report: io.Discard}
	d.progress.Receipt.Tree = testGit(t, s.dir, "rev-parse", "HEAD^{tree}")
	clis, err := parseReleaseCLIs(proofWorkflowFixture)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.chooseSet(clis); err == nil || !strings.Contains(err.Error(), "isn't enough") {
		t.Errorf("RELEASE_TYPE=patch with a schema change returned %v", err)
	}
	d.do[releaseTypeOption] = "tiny"
	if err := d.chooseSet(clis); err == nil || !strings.Contains(err.Error(), "tiny") {
		t.Errorf("an unknown RELEASE_TYPE returned %v", err)
	}
}

// The second patch doesn't touch scaling, but the first one did. So the result
// from v0.2.0 no longer covers it.
func TestAStepIsCarriedOnlyWhileItsCodeIsUnchanged(t *testing.T) {
	hardwareset.AllowSmallerSets(t)
	s := releasedSequence(t)
	s.change(t, "0.2.1", readSource)
	testGit(t, s.dir, "tag", "v0.2.1")
	s.change(t, "0.2.2", kindSource)
	set, err := planHardwareSet(s.dir, "HEAD", "v0.2.2", "")
	if err != nil {
		t.Fatal(err)
	}
	if set.Since != "v0.2.1" {
		t.Errorf("compared with %s, want v0.2.1", set.Since)
	}
	for _, step := range set.NotRun {
		want, reason := stepCarried, "v0.2.0"
		if history := hardwareset.New("v0.2.2", "v0.2.0", []string{readSource}); history.Changed(step.Step) != "" {
			want, reason = stepLeftOut, readSource+" changed after v0.2.0"
		}
		if step.Status != want || !strings.Contains(step.Reason, reason) {
			t.Errorf("%+v, want %s because of %s", step, want, reason)
		}
	}
}

// proveNext runs both release checks with the set and dispatches the tag.
func (s releaseSequence) proveNext(t *testing.T, tag string, set *hardwareSet) (int, string, error) {
	t.Helper()
	s.set = set
	s.run(t)
	s.commit(t, "Records of "+tag)
	return s.dispatchAs(t, tag)
}

func TestSmallerReleaseIsProvenByItsOwnSet(t *testing.T) {
	hardwareset.AllowSmallerSets(t)
	for name, path := range map[string]string{"security": "go.mod", "patch": kindSource} {
		t.Run(name, func(t *testing.T) {
			s := releasedSequence(t)
			s.change(t, "0.2.1", path)
			set, err := planHardwareSet(s.dir, "HEAD", "v0.2.1", "")
			if err != nil {
				t.Fatal(err)
			}
			if string(set.Type) != name {
				t.Fatalf("got a %s release", set.Type)
			}
			code, output, records := s.proveNext(t, "v0.2.1", &set)
			if records != nil {
				t.Errorf("the carried hardware record was refused: %v", records)
			}
			if code != 0 {
				t.Errorf("the smaller set returned %d\n%s", code, output)
			}
		})
	}
}

func TestProofIsRefusedWhenTheSetDoesNotMatchTheRelease(t *testing.T) {
	hardwareset.AllowSmallerSets(t)
	for name, tc := range map[string]struct {
		changed string
		claim   func(*hardwareSet) *hardwareSet
		want    string
	}{
		"a schema change with a patch's set": {schemaRecord, func(s *hardwareSet) *hardwareSet { return s }, "a patch release isn't enough"},
		"a reading change left out":          {readSource, func(s *hardwareSet) *hardwareSet { return s }, "leaves out other steps"},
		"the smaller set without saying so":  {kindSource, func(*hardwareSet) *hardwareSet { return nil }, "missing required step"},
		"a full set that isn't there": {kindSource, func(s *hardwareSet) *hardwareSet {
			return &hardwareSet{Type: hardwareset.Minor, Since: s.Since}
		}, "missing required step"},
		"another reason for a step": {"go.mod", func(s *hardwareSet) *hardwareSet { return s }, "leaves out other steps"},
		"an unknown type": {kindSource, func(s *hardwareSet) *hardwareSet {
			return &hardwareSet{Type: "tiny", NotRun: s.NotRun}
		}, `release type "tiny"`},
	} {
		t.Run(name, func(t *testing.T) {
			s := releasedSequence(t)
			// The set is planned before the change that it should have seen.
			s.change(t, "0.2.1", kindSource)
			set, err := planHardwareSet(s.dir, "HEAD", "v0.2.1", "")
			if err != nil {
				t.Fatal(err)
			}
			if tc.changed != kindSource {
				s.change(t, "0.2.1", tc.changed)
			}
			s.set = &set
			s.run(t)
			s.claim(t, tc.claim(&set))
			s.commit(t, "Records of v0.2.1")
			code, output, records := s.dispatchAs(t, "v0.2.1")
			if code != 1 || !strings.Contains(output, tc.want) {
				t.Errorf("returned %d, want a refusal with %q\n%s", code, tc.want, output)
			}
			if refused := records != nil; refused != (tc.changed == schemaRecord) {
				t.Errorf("the carried hardware record returned %v", records)
			}
		})
	}
}

// claim rewrites the set in the hardware receipt.
func (s releaseSequence) claim(t *testing.T, set *hardwareSet) {
	t.Helper()
	path := filepath.Join(s.proof, hardwareProofFile)
	receipt, err := decodeReleaseReceipt(readFile(t, path))
	if err != nil {
		t.Fatal(err)
	}
	receipt.Set = set
	body, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestHardwareRecordIsNotCarriedPastItsCode(t *testing.T) {
	hardwareset.AllowSmallerSets(t)
	for name, edit := range map[string]func(releaseSequence){
		"file store code": func(s releaseSequence) { s.write(t, "internal/provider/file_store_plan.go", "changed\n") },
		"the API version": func(s releaseSequence) { s.write(t, "ci/real-api/api-version", "v1.4.0\n") },
		"an edited record": func(s releaseSequence) {
			s.write(t, hardwareRecordFixture, string(readFile(t, filepath.Join(s.dir, hardwareRecordFixture)))+"\n")
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := releasedSequence(t)
			edit(s)
			s.change(t, "0.2.1", kindSource)
			s.kindWalkthrough(t)
			var output bytes.Buffer
			if err := realapi.CheckRecord(s.dir, true, &output); err == nil || strings.Contains(output.String(), "carried forward") {
				t.Errorf("the hardware record of v0.2.0 still covers this release: %v\n%s", err, output.String())
			}
		})
	}
}

// TestVersionBeforeTheTag checks that the runner uses the full set when the
// candidate's changelog still names an earlier release and RELEASE_TAG is
// unset.
func TestVersionBeforeTheTag(t *testing.T) {
	s := releasedSequence(t)
	if got := releasedVersion(s.dir, testGit(t, s.dir, "rev-parse", "HEAD"), ""); got != "v0.2.0" {
		t.Errorf("at its own tag: %q", got)
	}
	s.write(t, kindSource, "a candidate\n")
	s.commit(t, "Candidate source")
	head := testGit(t, s.dir, "rev-parse", "HEAD")
	if got := releasedVersion(s.dir, head, ""); got != "" {
		t.Errorf("past the tag: %q", got)
	}
	if got := releasedVersion(s.dir, head, "v0.3.0-rc.1"); got != "v0.3.0-rc.1" {
		t.Errorf("with a tag: %q", got)
	}
	s.change(t, "0.2.1")
	if got := releasedVersion(s.dir, testGit(t, s.dir, "rev-parse", "HEAD"), ""); got != "v0.2.1" {
		t.Errorf("before its tag: %q", got)
	}
}

func TestResumeKeepsTheSet(t *testing.T) {
	hardwareset.AllowSmallerSets(t)
	s := releasedSequence(t)
	s.change(t, "0.2.1", kindSource)
	set, err := planHardwareSet(s.dir, "HEAD", "v0.2.1", "")
	if err != nil {
		t.Fatal(err)
	}
	receipt := releaseReceipt{Version: sourceReceiptVersion, Environment: proofHardware, GoVersion: "go1.27.5",
		Tree: testGit(t, s.dir, "rev-parse", "HEAD^{tree}"), Set: &set}
	d := &hardwareReleaseDriver{directory: t.TempDir(), do: env{}, report: io.Discard, progress: hardwareProgress{Receipt: receipt}}
	if err := writeHardwareJSON(filepath.Join(d.directory, hardwareProgressFile), d.progress); err != nil {
		t.Fatal(err)
	}
	if err := d.loadProgress(); err != nil {
		t.Errorf("the same set couldn't resume: %v", err)
	}
	d.progress.Receipt.Set = &hardwareSet{Type: hardwareset.Minor}
	if err := d.loadProgress(); err == nil || !strings.Contains(err.Error(), releaseTypeOption) {
		t.Errorf("resuming a patch's run as a minor returned %v", err)
	}
}

func TestChangedPathsMatchGit(t *testing.T) {
	s := newReleaseSequence(t)
	s.write(t, "a/b/c.txt", "one\n")
	s.write(t, "a/kept.txt", "one\n")
	s.write(t, "becomes-a-directory", "one\n")
	s.write(t, "gone/deep/file.txt", "one\n")
	s.write(t, "script.sh", "one\n")
	s.commit(t, "Before")
	testGit(t, s.dir, "tag", "v0.2.0")
	for _, path := range []string{"becomes-a-directory", "gone"} {
		if err := os.RemoveAll(filepath.Join(s.dir, path)); err != nil {
			t.Fatal(err)
		}
	}
	s.write(t, "a/b/c.txt", "two\n")
	s.write(t, "becomes-a-directory/file.txt", "two\n")
	s.write(t, "new/deep/file.txt", "two\n")
	if err := os.Chmod(filepath.Join(s.dir, "script.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	s.commit(t, "After")
	got, err := changedPaths(s.dir, "refs/tags/v0.2.0", "HEAD")
	if want := testGit(t, s.dir, "diff", "--name-only", "--no-renames", "v0.2.0", "HEAD"); err != nil || strings.Join(got, "\n") != want {
		t.Errorf("got %v, %v, want\n%s", got, err, want)
	}
}

func TestMajorReleaseUpgradesFromEachSupportedRelease(t *testing.T) {
	t.Parallel()
	step := releaseStep{hardwareTerraform, "upgrade-from-v0.3.2"}
	if hardwareTier(step) != 1 || !isUpgradeStep(step.Step) || hardwareClusterName(step) != "upgrade-terraform" {
		t.Errorf("tier %d, upgrade %t, cluster %q", hardwareTier(step), isUpgradeStep(step.Step), hardwareClusterName(step))
	}
	selection := hardwareUpgradeSelection(step.Step)
	if want := append(hardwareUpgradeSelection(stepUpgrade), "PREVIOUS=v0.3.2"); !slices.Equal(selection, want) {
		t.Errorf("selects %v, want %v", selection, want)
	}
	if _, err := releaseMakeArgs(append([]string{targetUpgradeReal}, selection...)); err != nil {
		t.Error(err)
	}
	if _, err := releaseMakeArgs([]string{targetUpgradeReal, "PREVIOUS=main"}); err == nil {
		t.Error("PREVIOUS took something other than a release")
	}
	log := strings.NewReader(upgradePassLog())
	if err := new(hardwareReleaseDriver).verifyReleaseTestLog(step.Step, log, nil); err != nil {
		t.Error(err)
	}
	approval := hardwareOverride{Release: "v1.0.0", Steps: []hardwareOverrideStep{{releaseStep: step, Reason: "Lab outage."}}}
	if _, err := approval.requiredSteps("v1.0.0", "../../..", []releaseStep{step}); err == nil || !strings.Contains(err.Error(), "upgrade cannot be overridden") {
		t.Errorf("an override of the upgrade returned %v", err)
	}
}

func TestSupportedReleasesMatchTheSecurityPolicy(t *testing.T) {
	t.Parallel()
	policy := bytes.Join(bytes.Fields(readFile(t, "../../../SECURITY.md")), []byte(" "))
	latestOnly := bytes.Contains(policy, []byte("Fixes go into the latest release. There's no long-term support branch"))
	if latestOnly != (len(otherSupportedReleases) == 0) {
		t.Errorf("SECURITY.md supports only the latest release = %t, and a major release also upgrades from %v", latestOnly, otherSupportedReleases)
	}
}
