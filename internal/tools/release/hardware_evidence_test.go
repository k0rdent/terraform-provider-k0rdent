package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

func evidenceDriver(t *testing.T) (*hardwareReleaseDriver, releaseSequence) {
	t.Helper()
	s := newReleaseSequence(t)
	testGit(t, s.dir, "tag", "v0.1.0")
	s.change(t, "0.2.0", kindSource)
	cfg := env{"K0RDENT_ENDPOINT": "https://h", "REAL_API_CONFIRM": "h", "K0RDENT_REGION": "region", "K0RDENT_PROJECT": "project", "REAL_API_KUBE_CONTEXT": "hardware", "RELEASE_PROOF_DIR": s.proof, "RELEASE_CLI_DIR": s.proof, "ACC_REAL_CLUSTER_TYPE": "type", "ACC_REAL_WORKER_POOL": "workers", "RELEASE_TAG": "v0.2.0", "PREVIOUS": "v0.0.9", "PATH": os.Getenv("PATH")}
	d, err := newHardwareReleaseDriver(cfg, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if err = d.chooseSet([]string{hardwareTerraform, "tofu/1.13.11"}); err != nil {
		t.Fatal(err)
	}
	return d, s
}

func TestEvidenceCheckout(t *testing.T) {
	for _, mode := range []string{"untracked", "head", "tree", "during"} {
		t.Run(mode, func(t *testing.T) {
			d, s := evidenceDriver(t)
			stub := "#!/bin/sh\necho started >$RELEASE_PROOF_DIR/started\n"
			switch mode {
			case "untracked":
				s.write(t, "extra.go", "package main")
			case "head":
				testGit(t, s.dir, "commit", "--allow-empty", "-qm", "New head")
			case "tree":
				s.write(t, "main.go", "package main\n// changed")
				s.commit(t, "New tree")
			case "during":
				stub += "echo changed >>main.go\n"
			}
			evidenceMake(t, d, stub)
			err := d.runMake(t.Context(), fixtureStep(stepPreflight), []string{"live-preflight"}, nil)
			if err == nil {
				t.Error("accepted changed checkout")
			}
			if _, err := os.Stat(filepath.Join(s.proof, "started")); (err == nil) != (mode == "during") {
				t.Errorf("start check: %v", err)
			}
		})
	}
}

func evidenceMake(t *testing.T, d *hardwareReleaseDriver, stub string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(d.directory, "make"), []byte(stub), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", d.directory+":"+os.Getenv("PATH"))
}

func TestEvidenceAttempt(t *testing.T) {
	d, s := evidenceDriver(t)
	d.progress.Receipt.Steps = passedRows(d.steps)
	if err := writeHardwareJSON(filepath.Join(s.proof, hardwareProgressFile), d.progress); err != nil {
		t.Fatal(err)
	}
	evidenceMake(t, d, "#!/bin/sh\ncat $RELEASE_PROOF_DIR/hardware-progress.json > $RELEASE_PROOF_DIR/during\n")
	if err := d.runMake(t.Context(), upgradeStep, []string{"live-preflight"}, nil); err != nil {
		t.Fatal(err)
	}
	raw := readFile(t, filepath.Join(s.proof, "during"))
	var during hardwareProgress
	if err := json.Unmarshal(raw, &during); err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(raw, []byte("in_flight")) {
		t.Error("attempt not persisted before child")
	}
	for _, row := range during.Receipt.Steps {
		if row.Status == proofPassed && (row.Step == stepSweep || row.Step == stepUpgrade) {
			t.Errorf("child saw stale %s pass", row.Step)
		}
	}
}

func TestEvidencePrevious(t *testing.T) {
	d, s := evidenceDriver(t)
	evidenceMake(t, d, "#!/bin/sh\necho \"$*\" >>$RELEASE_PROOF_DIR/calls\ncat <<'END'\n"+upgradePassLog()+"END\n")
	for _, step := range []releaseStep{upgradeStep, upgradeStep, fixtureStep(stepUpgradeWalkthroughs)} {
		if err := d.runHardwareUpgrade(t.Context(), step); err != nil {
			t.Fatal(err)
		}
	}
	if calls := readFile(t, filepath.Join(s.proof, "calls")); bytes.Count(calls, []byte("PREVIOUS=v0.1.0 ")) != 3 {
		t.Errorf("unbound upgrades: %s", calls)
	}
	path := filepath.Join(s.proof, hardwareProgressFile)
	if err := writeHardwareJSON(path, d.progress); err != nil {
		t.Fatal(err)
	}
	if raw := readFile(t, path); !bytes.Contains(raw, []byte(testGit(t, s.dir, "rev-parse", "v0.1.0"))) {
		t.Error("missing previous commit")
	}
	saved := d.progress.Receipt
	testGit(t, s.dir, "tag", "-f", "v0.1.0")
	if err := d.chooseSet([]string{hardwareTerraform, "tofu/1.13.11"}); err != nil {
		t.Fatal(err)
	}
	if err := d.loadProgress(); err == nil {
		t.Error("resumed across moved tag")
	}
	if _, err := saved.verifySet(s.dir, "HEAD", "v0.2.0", d.steps); err == nil {
		t.Error("accepted receipt across moved tag")
	}
}

func TestEvidenceStorage(t *testing.T) {
	d, _ := previousReleaseMake(t, realapi.UpgradeStorageSkip+"\n"+upgradePassLog())
	step := fixtureStep(stepUpgradeWalkthroughs)
	row, err := runHardwareStep(t.Context(), d, step)
	if err != nil {
		t.Fatal(err)
	}
	if err = d.record(row, nil); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(d.progress.Receipt.Steps, qualifiesForHardwareWait) {
		t.Error("file store omission has no deferred result")
	}
	if err = d.verifyReleaseTestLog(step.Step, strings.NewReader(upgradePassLog()+"--- SKIP: "+testmatrix.PipelineUpgradeTest+"/walkthrough/network (0s)\n"), nil); err == nil {
		t.Error("accepted skipped directory")
	}
}

func TestEvidenceOverride(t *testing.T) {
	d, s := evidenceDriver(t)
	d.progress.Receipt.Steps = passedRows(d.steps)
	for i, row := range d.progress.Receipt.Steps {
		if row.Step == stepUpgradeWalkthroughs {
			d.progress.Receipt.Steps[i].Status = proofNotProven
			d.do[hardwareOverrideFile] = filepath.Join(s.proof, "approval")
			if err := writeHardwareJSON(d.do[hardwareOverrideFile], hardwareOverride{Release: "v0.2.0", Steps: []hardwareOverrideStep{{releaseStep: row.releaseStep, Reason: "No time."}}}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := writeHardwareJSON(filepath.Join(s.proof, hardwareProgressFile), d.progress); err != nil {
		t.Fatal(err)
	}
	if err := d.finalizeOverride(t.Context()); err == nil || !strings.Contains(err.Error(), proofNotProven) {
		t.Errorf("override with an unproven upgrade: %v", err)
	}
}

func TestEvidenceKilledMake(t *testing.T) {
	d, _ := previousReleaseMake(t, fmt.Sprintf(neverCreatedLog, 1))
	evidenceMake(t, d, "#!/bin/sh\ncat <<'END'\n"+fmt.Sprintf(neverCreatedLog, 1)+"END\nkill -KILL $$\n")
	err := d.runHardwareUpgrade(t.Context(), upgradeStep)
	if err == nil || errors.Is(err, errPreviousReleaseCreate) {
		t.Errorf("killed make qualified for retry: %v", err)
	}
}

func TestEvidenceKilledUpgrade(t *testing.T) {
	for _, bad := range []string{"signal: killed", "Apply complete! Resources: 1 added", "Creation complete after 1h", "exit status 137"} {
		log := strings.Replace(fmt.Sprintf(neverCreatedLog, 1), "server 1 never booted", bad, 1)
		d, calls := previousReleaseMake(t, log, upgradePassLog())
		if err := d.runHardwareUpgrade(t.Context(), upgradeStep); err == nil || calls() != 1 {
			t.Errorf("retried %q, calls %d", bad, calls())
		}
	}
}

func TestEvidenceDeferredReport(t *testing.T) {
	d, _ := previousReleaseMake(t, realapi.UpgradeStorageSkip+"\n"+upgradePassLog())
	step := fixtureStep(stepUpgradeWalkthroughs)
	d.steps = []releaseStep{step, sweepStep}
	row, err := runHardwareStep(t.Context(), d, step)
	if err != nil {
		t.Fatal(err)
	}
	if err = d.record(row, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(d.completedTier(3), "upgrade-file-stores") {
		t.Errorf("tier decision %q", d.completedTier(3))
	}
	if err = d.record(releaseProofRow{releaseStep: sweepStep, Status: proofPassed}, nil); err != nil {
		t.Fatal(err)
	}
	rec := d.progress.Receipt
	if err = verifyHardwareReceipt(rec, d.steps, "", "", true); err != nil {
		t.Error(err)
	}
	if err = verifyHardwareReceipt(rec, d.steps, "", "", false); err == nil {
		t.Error("no release decision required")
	}
	if _, err = hardwareResumeIndex(d.steps, "upgrade-file-stores", rec.Steps); err != nil {
		t.Error(err)
	}
}

func TestEvidenceCandidateTag(t *testing.T) {
	_, s := evidenceDriver(t)
	const latest = "v1000000000.0.1"
	testGit(t, s.dir, "tag", latest)
	set, err := planHardwareSet(s.dir, "HEAD", "", "")
	if err != nil || set.Since != latest {
		t.Fatalf("candidate upgrades from %q: %v", set.Since, err)
	}
}

func TestEvidenceSkippedRetry(t *testing.T) {
	d, _ := evidenceDriver(t)
	d.progress.Receipt.Steps = []releaseProofRow{{releaseStep: upgradeStep, Status: proofNotProven}}
	if err := d.record(releaseProofRow{releaseStep: upgradeStep, Status: proofSkipped, Reason: skippedAfterFailure}, nil); err != nil {
		t.Fatal(err)
	}
	if row := d.progress.Receipt.Steps[0]; row.Status != proofNotProven {
		t.Errorf("skipped retry discarded last result: %+v", row)
	}
}
