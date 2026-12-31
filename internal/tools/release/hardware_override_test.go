package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

const overrideTagFixture = "v0.2.0"
const blockedReviewLogin = "fixture-reviewer"
const blockedReviewName = "Riveth"
const overrideFixture = `{"release":"v0.2.0","steps":[
	{"cli":"terraform/1.15.5","step":"pipeline-shared","reason":"Lab access expired."},
	{"cli":"terraform/1.16.7","step":"storage","reason":"The run stopped after recovery."}
]}`

func writeOverrideTestRules(t *testing.T, repo string) {
	t.Helper()
	dir := filepath.Join(repo, ".github", "public-text")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"denylist.txt":  "",
		"allowlist.txt": "",
		"hashed.txt": fmt.Sprintf("gh-login:i:%x\nname:i:%x\n",
			sha256.Sum256([]byte(blockedReviewLogin)), sha256.Sum256([]byte(strings.ToLower(blockedReviewName)))),
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestHardwareOverrideDocumentationKeepsPassRule(t *testing.T) {
	t.Parallel()
	doc := strings.Join(strings.Fields(string(readFile(t, "../../../TESTING.md"))), " ")
	for _, text := range []string{
		"Tier 1 and the final sweep must pass on hardware.",
		"A provider failure blocks release.",
		"An explicit override entry can excuse an individual step only if the release notes name it.",
	} {
		if !strings.Contains(doc, text) {
			t.Errorf("hardware instructions omit %q", text)
		}
	}
}

func TestHardwareDriverWritesAnApprovedPartialReceipt(t *testing.T) {
	t.Setenv("REAL_API_KUBE_CONTEXT", "")
	t.Setenv("REAL_API_VERSION", "v1.3.3")
	repo := t.TempDir()
	testGit(t, repo, "init", "-q")
	writeFixtureFile := func(path string, data []byte) {
		t.Helper()
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(repo, ".github", "workflows"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFixtureFile(filepath.Join(repo, ".github", "workflows", "ci.yml"), []byte(proofWorkflowFixture))
	writeFixtureFile(filepath.Join(repo, "TESTING.md"), readFile(t, "../../../TESTING.md"))
	writeFixtureFile(filepath.Join(repo, ".go-release-version"), []byte(strings.TrimPrefix(runtime.Version(), "go")))
	writeOverrideTestRules(t, repo)
	testGit(t, repo, "add", ".")
	testGit(t, repo, "commit", "-qm", "Provider source")
	t.Chdir(repo)
	if err := os.MkdirAll(filepath.Join(repo, recordDirectory), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFixtureFile(hardwareRecordFixture, []byte("{}\n"))

	private := t.TempDir()
	approval := filepath.Join(private, "approval.json")
	writeFixtureFile(approval, []byte(overrideFixture))
	cfg := env{
		"K0RDENT_ENDPOINT": "https://hardware.invalid", "REAL_API_CONFIRM": "hardware.invalid",
		"K0RDENT_REGION": "region", "K0RDENT_PROJECT": "project", "REAL_API_KUBE_CONTEXT": "hardware",
		"RELEASE_PROOF_DIR": private, "RELEASE_CLI_DIR": private, "ACC_REAL_CLUSTER_TYPE": "type",
		"ACC_REAL_WORKER_POOL": "workers", "ACC_REAL_TOKEN_SCOPE_PROJECT": "other-project",
		"RELEASE_TAG": overrideTagFixture, "HARDWARE_OVERRIDE_FILE": approval,
	}
	var report bytes.Buffer
	driver, err := newHardwareReleaseDriver(cfg, &report)
	if err != nil {
		t.Fatal(err)
	}
	clis, err := parseReleaseCLIs(proofWorkflowFixture)
	if err != nil {
		t.Fatal(err)
	}
	driver.progress.Receipt.APIVersion = "v1.3.3"
	progressFile := filepath.Join(private, hardwareProgressFile)
	proofFile := filepath.Join(private, hardwareProofFile)
	const recovery = "pipeline-shared"
	for _, step := range hardwareReleaseSteps(clis) {
		switch step.Step {
		case "storage":
			continue
		case recovery:
			driver.progress.Receipt.Steps = append(driver.progress.Receipt.Steps, releaseProofRow{releaseStep: step, Status: "failed"})
		default:
			driver.progress.Receipt.Steps = append(driver.progress.Receipt.Steps, releaseProofRow{releaseStep: step, Status: "passed", PoolGrowth: fixtureGrowth(step.Step), GrowthShown: fixtureShown(step.Step), ClusterTypeUpgrade: fixtureGrowth(step.Step), ClearedTaint: fixtureCleared(step.Step), FakeDrift: fixtureGrowth(step.Step)})
		}
	}
	if err := writeHardwareJSON(progressFile, driver.progress); err != nil {
		t.Fatal(err)
	}
	if err := startHardwareRelease(t.Context(), cfg, &report); err != nil {
		t.Fatalf("could not finalize saved hardware run: %v", err)
	}
	checkApprovedProof(t, proofFile, repo, recovery)
	checkRejectedOverrides(t, driver, cfg, progressFile, proofFile, approval, writeFixtureFile)
}

func checkApprovedProof(t *testing.T, proofFile, repo, recovery string) {
	t.Helper()
	var receipt proofRecordFixture
	if err := json.Unmarshal(readFile(t, proofFile), &receipt); err != nil {
		t.Fatal(err)
	}
	if want := testGit(t, repo, "hash-object", hardwareRecordFixture); receipt.Record != want {
		t.Errorf("receipt record hash %q, want %s", receipt.Record, want)
	}
	if receipt.GoVersion != runtime.Version() {
		t.Errorf("receipt Go version %q, want %s", receipt.GoVersion, runtime.Version())
	}
	if !strings.Contains(string(receipt.Override), recovery) ||
		!strings.Contains(string(receipt.Override), "storage") ||
		!strings.Contains(string(receipt.Override), "Lab access expired.") ||
		slices.ContainsFunc(receipt.Steps, func(step proofStepFixture) bool { return step.Status != "passed" || step.Step == recovery }) {
		t.Fatalf("receipt did not distinguish passed steps from the approval: %+v", receipt)
	}
}

func checkRejectedOverrides(t *testing.T, driver *hardwareReleaseDriver, cfg env, progressFile, proofFile, approval string, writeFixtureFile func(string, []byte)) {
	t.Helper()
	var report bytes.Buffer
	if err := os.Remove(proofFile); err != nil {
		t.Fatal(err)
	}
	bad := strings.Replace(overrideFixture, "Lab access expired.", "Approved by "+blockedReviewLogin+" after the lab outage.", 1)
	writeFixtureFile(approval, []byte(bad))
	if err := startHardwareRelease(t.Context(), cfg, &report); err == nil || !strings.Contains(err.Error(), "public text") ||
		strings.Contains(err.Error(), blockedReviewLogin) {
		t.Errorf("hardware finalization with a private reason returned %v", err)
	}
	if _, err := os.Stat(proofFile); !os.IsNotExist(err) {
		t.Errorf("a private reason left a receipt: %v", err)
		if err := os.Remove(proofFile); err != nil {
			t.Fatal(err)
		}
	}
	writeFixtureFile(approval, []byte(overrideFixture))
	driver.progress.Receipt.Steps[len(driver.progress.Receipt.Steps)-1].Status = "failed"
	if err := writeHardwareJSON(progressFile, driver.progress); err != nil {
		t.Fatal(err)
	}
	if err := startHardwareRelease(t.Context(), cfg, &report); err == nil || !strings.Contains(err.Error(), "sweep") {
		t.Fatalf("approval after a failed sweep returned %v", err)
	}
	if _, err := os.Stat(proofFile); !os.IsNotExist(err) {
		t.Fatalf("failed sweep left a receipt: %v", err)
	}
}

func TestSignedHardwareOverrideRequiresAnExactReleaseAndPassedSweep(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		name, edit, want string
		failedSweep      bool
	}{
		{name: "approved"},
		{name: "reason names a login", edit: strings.Replace(overrideFixture, "Lab access expired.", "Approved by "+blockedReviewLogin+" after the lab outage.", 1), want: "public text"},
		{name: "reason names a person", edit: strings.Replace(overrideFixture, "Lab access expired.", "Approved by "+blockedReviewName+" after the lab outage.", 1), want: "public text"},
		{name: "missing approval", edit: "missing", want: "missing required step"},
		{name: "wrong release", edit: strings.Replace(overrideFixture, overrideTagFixture, "v0.2.1", 1), want: "v0.2.0"},
		{name: "incomplete approval", edit: `{"release":"v0.2.0","steps":[{"cli":"terraform/1.15.5","step":"pipeline-shared","reason":"Lab access expired."}]}`, want: "storage"},
		{name: "overrides a passed step", edit: strings.Replace(overrideFixture, "storage", "pipeline-core", 1), want: "pipeline-core"},
		{name: "overrides upgrade", edit: strings.Replace(overrideFixture, "storage", "upgrade", 1), want: "the hardware upgrade cannot be overridden"},
		{name: "failed sweep", failedSweep: true, want: "sweep"},
		{name: "overrides sweep", edit: strings.Replace(overrideFixture, "storage", "sweep", 1), want: "sweep"},
	} {
		t.Run(row.name, func(t *testing.T) {
			fixture := syntheticProofCommit(t, func(_, hardware *proofRecordFixture) {
				hardware.Steps = slices.DeleteFunc(hardware.Steps, func(step proofStepFixture) bool {
					return step.Step == "pipeline-shared" || step.Step == "storage"
				})
				if row.failedSweep {
					hardware.Steps[len(hardware.Steps)-1].Status = "failed"
				}
				if row.edit != "missing" {
					approval := row.edit
					if approval == "" {
						approval = overrideFixture
					}
					hardware.Override = json.RawMessage(approval)
				}
			}, false)
			outputs := filepath.Join(t.TempDir(), "output")
			code, output := fixture.verifyWithEnv(t, true, "release-operator", env{"RELEASE_TAG": overrideTagFixture, "GITHUB_OUTPUT": outputs})
			if row.want != "" {
				if code != 1 || !strings.Contains(output, row.want) || strings.Contains(output, blockedReviewLogin) ||
					strings.Contains(output, blockedReviewName) {
					t.Fatalf("proof returned %d\n%s", code, output)
				}
				return
			}
			if code != 0 {
				t.Fatalf("approved proof returned %d\n%s", code, output)
			}
			encoded, ok := strings.CutPrefix(strings.TrimSpace(string(readFile(t, outputs))), "hardware_notes=")
			var notes string
			if !ok || json.Unmarshal([]byte(encoded), &notes) != nil ||
				!strings.Contains(notes, "terraform/1.15.5 pipeline-shared") ||
				!strings.Contains(notes, "terraform/1.16.7 storage") ||
				!strings.Contains(notes, "pipeline-shared - Lab access expired.") || strings.ContainsRune(notes, '\u2014') {
				t.Fatalf("release notes did not report the hardware gaps: %q", notes)
			}
		})
	}
}
