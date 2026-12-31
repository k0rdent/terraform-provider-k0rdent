package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const proofCommitFixture = "0123456789abcdef0123456789abcdef01234567"

const proofWorkflowFixture = `jobs:
  testacc:
    strategy:
      matrix:
        # Pinned compatibility coverage is separate from the two current releases.
        terraform: ["1.16.7", "1.17.2", "1.15.5"]
  testacc-opentofu:
    strategy:
      matrix:
        tofu: ["1.12.13", "1.13.11"]
`

const fixtureCapacitySource = "quota-prometheus"

type proofRecordFixture struct {
	CapacitySource string             `json:"capacity_source,omitempty"`
	ProvenOnKind   []string           `json:"proven_on_kind,omitempty"`
	SecondProject  []releaseStep      `json:"second_project,omitempty"`
	APIVersion     string             `json:"api_version,omitempty"`
	Set            *hardwareSet       `json:"set,omitempty"`
	GoVersion      string             `json:"go_version,omitempty"`
	Version        int                `json:"version"`
	Environment    string             `json:"environment"`
	Commit         string             `json:"commit,omitempty"`
	Tree           string             `json:"tree,omitempty"`
	Record         string             `json:"record,omitempty"`
	Steps          []proofStepFixture `json:"steps"`
	Override       json.RawMessage    `json:"override,omitempty"`
	Extra          []extraProofRow    `json:"extra,omitempty"`
}

type proofStepFixture struct {
	CLI                string `json:"cli"`
	Step               string `json:"step"`
	Status             string `json:"status"`
	Reason             string `json:"reason,omitempty"`
	PoolGrowth         string `json:"pool_growth,omitempty"`
	FakeDrift          string `json:"fake_drift,omitempty"`
	WaitingForHardware bool   `json:"waiting_for_hardware,omitempty"`
	WaitingForPlatform int    `json:"waiting_for_platform,omitempty"`
}

func proofFixtures() (proofRecordFixture, proofRecordFixture) {
	kind := proofRecordFixture{Version: 1, Environment: "kind", Commit: proofCommitFixture}
	hardware := proofRecordFixture{CapacitySource: fixtureCapacitySource, Version: 1, Environment: "hardware", Commit: proofCommitFixture}
	for _, step := range [][2]string{
		{"terraform/1.15.5", "preflight"}, {"terraform/1.15.5", "upgrade"}, {"tofu/1.12.13", "networks"},
		{"terraform/1.15.5", "pipeline-core"}, {"terraform/1.15.5", "pipeline-shared"},
		{"terraform/1.15.5", "pipeline-recovery"}, {"terraform/1.15.5", "pipeline-tokens"},
		{"terraform/1.15.5", "pipeline-scale"}, {"tofu/1.13.11", "upgrade-walkthroughs"},
		{"terraform/1.16.7", "storage"}, {"terraform/1.17.2", "rest"},
		{"terraform/1.15.5", "pipeline-early-deletes"},
		{"terraform/1.15.5", "sweep"},
	} {
		hardware.Steps = append(hardware.Steps, proofStepFixture{CLI: step[0], Step: step[1], Status: "passed", PoolGrowth: fixtureGrowth(step[1]), FakeDrift: fixtureGrowth(step[1])})
	}
	for _, cli := range []string{"terraform/1.15.5", "terraform/1.16.7", "terraform/1.17.2", "tofu/1.12.13", "tofu/1.13.11"} {
		for _, step := range []string{"verify", "upgrade", "pipeline", "TestAccPipeline_CreateFails/adopt-destroy", "TestAccPipeline_CreateFails/replace-destroy"} {
			kind.Steps = append(kind.Steps, proofStepFixture{CLI: cli, Step: step, Status: "passed"})
		}
	}
	return kind, hardware
}

func proveRelease(t *testing.T, workflow string, kind, hardware proofRecordFixture) (int, string) {
	t.Helper()
	return proveReleaseWithEnv(t, workflow, kind, hardware, env{})
}

func proveReleaseWithEnv(t *testing.T, workflow string, kind, hardware proofRecordFixture, e env) (int, string) {
	t.Helper()
	root := t.TempDir()
	write := func(name string, data []byte) string {
		t.Helper()
		path := filepath.Join(root, name)
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	encode := func(receipt proofRecordFixture) []byte {
		t.Helper()
		data, err := json.Marshal(receipt)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	commit := testGit(t, ".", "rev-parse", "HEAD")
	set, err := planHardwareSet("", commit, releasedVersion("", commit, e["RELEASE_TAG"]), "minor")
	if err != nil {
		t.Fatal(err)
	}
	hardware.Set = &set
	pin := "go" + testGit(t, ".", "show", commit+":.go-release-version")
	for _, r := range []*proofRecordFixture{&kind, &hardware} {
		if r.Commit == proofCommitFixture {
			r.Commit = commit
		}
		r.GoVersion = pin
	}
	args := []string{"proof", commit, write("ci.yml", []byte(workflow)),
		write("kind.json", encode(kind)), write("hardware.json", encode(hardware))}
	var stdout, stderr bytes.Buffer
	code := run(args, e, &stdout, &stderr)
	return code, stdout.String() + stderr.String()
}

func TestReleaseProofRequiresKindAndAnExplicitHardwareDecision(t *testing.T) {
	t.Parallel()
	approved := env{acceptWaitingHardware: "1"}
	for _, tc := range []struct {
		name, step, status string
		markWaiting        bool
		removeKind         bool
		e                  env
		want, reason       string
	}{
		{"waiting with approval", stepRest, "failed", true, false, approved, "", ""},
		{"waiting with approval and no reason", stepRest, "failed", true, false, approved, "cannot defer", " "},
		{"waiting without approval", stepRest, "failed", true, false, env{}, "requires a release decision", ""},
		{"kind still required", stepRest, "failed", true, true, approved, "kind receipt is missing required step", ""},
		{"provider failure", stepRest, "failed", false, false, approved, "has status", ""},
		{"Tier 1 must pass", stepPipelineCore, "failed", true, false, approved, "cannot defer", ""},
		{"sweep must pass", stepSweep, "failed", true, false, approved, "cannot defer", ""},
		{"skipping is not a hardware observation", stepRest, "skipped", true, false, approved, "cannot defer", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			kind, hardware := proofFixtures()
			index := slices.IndexFunc(hardware.Steps, func(s proofStepFixture) bool { return s.Step == tc.step })
			row := &hardware.Steps[index]
			row.Status, row.WaitingForHardware, row.Reason = tc.status, tc.markWaiting, "The API reported too few free nodes."
			if tc.reason != "" {
				row.Reason = tc.reason
			}
			if tc.removeKind {
				kind.Steps = kind.Steps[1:]
			}
			code, output := proveReleaseWithEnv(t, proofWorkflowFixture, kind, hardware, tc.e)
			if tc.want == "" && code != 0 || tc.want != "" && (code == 0 || !strings.Contains(output, tc.want)) {
				t.Errorf("exit %d, output %s, expected %q", code, output, tc.want)
			}
		})
	}
}

func TestReleaseProofRefusesMissingKindStep(t *testing.T) {
	t.Parallel()
	kind, hardware := proofFixtures()
	if code, text := proveRelease(t, proofWorkflowFixture, kind, hardware); code != 0 {
		t.Fatalf("complete release proof returned %d\n%s", code, text)
	}
	kind.Steps = slices.DeleteFunc(kind.Steps, func(step proofStepFixture) bool {
		return step.CLI == "terraform/1.16.7" && step.Step == "pipeline"
	})
	code, text := proveRelease(t, proofWorkflowFixture, kind, hardware)
	if code != 1 || !strings.Contains(text, "kind receipt is missing required step terraform/1.16.7 pipeline") {
		t.Fatalf("missing kind pipeline step returned %d\n%s", code, text)
	}
}

func TestReleaseProofRefusesInvalidReceipts(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name string
		edit func(*proofRecordFixture, *proofRecordFixture)
		want string
	}{
		{"wrong commit", func(_ *proofRecordFixture, hardware *proofRecordFixture) {
			hardware.Commit = strings.Repeat("1", 40)
		}, "hardware receipt is for commit"},
		{"kind supplied as hardware", func(kind, hardware *proofRecordFixture) {
			*hardware = *kind
		}, `hardware receipt describes environment "kind"`},
		{"failed pipeline", func(kind, _ *proofRecordFixture) {
			kind.Steps[2].Status = "failed"
		}, `kind receipt step terraform/1.15.5 pipeline has status "failed"`},
		{"duplicate step", func(kind, _ *proofRecordFixture) {
			kind.Steps = append(kind.Steps, kind.Steps[0])
		}, "kind receipt has duplicate step terraform/1.15.5 verify"},
		{"missing sweep", func(_ *proofRecordFixture, hardware *proofRecordFixture) {
			hardware.Steps = hardware.Steps[:len(hardware.Steps)-1]
		}, "hardware receipt is missing required step terraform/1.15.5 sweep"},
		{"skipped required upgrade", func(_ *proofRecordFixture, hardware *proofRecordFixture) {
			for i, step := range hardware.Steps {
				if step.Step == "upgrade" {
					hardware.Steps[i].Status = "skipped"
					hardware.Steps[i].Reason = "capacity"
				}
			}
		}, `hardware receipt step terraform/1.15.5 upgrade has status "skipped"`},
		{"upgrade not proven", func(_ *proofRecordFixture, hardware *proofRecordFixture) {
			hardware.Steps[1].Status = "not proven"
			hardware.Steps[1].Reason = "The previous release didn't create its cluster, so this build wasn't tested."
		}, `hardware receipt step terraform/1.15.5 upgrade has status "not proven"`},
		{"required workflow skipped for capacity", func(_ *proofRecordFixture, hardware *proofRecordFixture) {
			hardware.Steps[3].Status = "skipped"
			hardware.Steps[3].Reason = "capacity"
		}, `hardware receipt step terraform/1.15.5 pipeline-core has status "skipped"`},
		{"required step on another CLI version", func(_ *proofRecordFixture, hardware *proofRecordFixture) {
			hardware.Steps[3].CLI = "terraform/1.16.7"
		}, `hardware receipt has unexpected step "terraform/1.16.7" "pipeline-core"`},
		{"third tier storage failed", func(_ *proofRecordFixture, hardware *proofRecordFixture) {
			hardware.Steps[len(hardware.Steps)-4].Status = "failed"
		}, `hardware receipt step terraform/1.16.7 storage has status "failed"`},
		{"workflow recorded before the upgrade", func(_ *proofRecordFixture, hardware *proofRecordFixture) {
			hardware.Steps[1], hardware.Steps[3] = hardware.Steps[3], hardware.Steps[1]
		}, "hardware receipt has terraform/1.15.5 pipeline-core before terraform/1.15.5 upgrade"},
		{"sweep ran before the last step", func(_ *proofRecordFixture, hardware *proofRecordFixture) {
			last := len(hardware.Steps) - 1
			hardware.Steps[last-1], hardware.Steps[last] = hardware.Steps[last], hardware.Steps[last-1]
		}, "hardware receipt must record the sweep after all other steps"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			kind, hardware := proofFixtures()
			tt.edit(&kind, &hardware)
			code, text := proveRelease(t, proofWorkflowFixture, kind, hardware)
			if code != 1 || !strings.Contains(text, tt.want) {
				t.Fatalf("want a refusal containing %q, got exit %d\n%s", tt.want, code, text)
			}
		})
	}
}

func TestReleaseProofUsesTheAcceptanceMatrix(t *testing.T) {
	t.Parallel()
	kind, hardware := proofFixtures()
	newCI := strings.Replace(proofWorkflowFixture, "1.17.2", "1.17.3", 1)
	if code, text := proveRelease(t, newCI, kind, hardware); code != 1 || !strings.Contains(text, "terraform/1.17.2") {
		t.Fatalf("out-of-date CLI receipt returned %d\n%s", code, text)
	}
	for _, receipt := range []*proofRecordFixture{&kind, &hardware} {
		for i, step := range receipt.Steps {
			if step.CLI == "terraform/1.17.2" {
				receipt.Steps[i].CLI = "terraform/1.17.3"
			}
		}
	}
	if code, text := proveRelease(t, newCI, kind, hardware); code != 0 {
		t.Fatalf("updated CLI receipt returned %d\n%s", code, text)
	}
}

func TestReleaseProofRecordsOnlyTheVerifiedKindPlatformWait(t *testing.T) {
	kind, hardware := proofFixtures()
	step := &kind.Steps[2]
	step.WaitingForPlatform, step.Reason = 22, "The guard passed and the platform probe reproduced the failure."
	if code, text := proveRelease(t, proofWorkflowFixture, kind, hardware); code != 0 {
		t.Fatalf("verified platform wait returned %d\n%s", code, text)
	}
	step.Status = "failed"
	if code, text := proveRelease(t, proofWorkflowFixture, kind, hardware); code == 0 || !strings.Contains(text, "cannot defer") {
		t.Fatalf("failed kind guard passed as a platform wait: %d %s", code, text)
	}
}
