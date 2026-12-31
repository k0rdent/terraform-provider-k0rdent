package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const comparisonLine = "PASS fake drift 46 operations compared\n"

func TestTheComparisonHasItsOwnVerdict(t *testing.T) {
	step, sweep := fixtureStep(stepRest), fixtureStep(stepSweep)
	for _, tc := range []struct{ name, line, want string }{
		{"passed", comparisonLine, proofPassed},
		{"failed", "FAIL fake drift /run/compare.txt\n", proofFailed},
		{"skipped", "SKIP fake drift a walkthrough didn't finish\n", proofFailed},
		{"failed and passed", "FAIL fake drift x\n" + comparisonLine, proofFailed},
		{"missing", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := hardwarePlatformDriver(t, 3, 0)
			evidenceMake(t, d, "#!/bin/sh\ncat <<'END'\n"+strings.Replace(restPassLog, comparisonLine, tc.line, 1)+"END\n")
			row, err := runHardwareStep(t.Context(), d, step)
			if err != nil || row.Status != proofPassed || row.PoolGrowth != proofPassed || row.FakeDrift != tc.want {
				t.Fatalf("rest: %+v, %v, want it to pass with comparison %q", row, err, tc.want)
			}
			receipt := releaseReceipt{CapacitySource: fixtureCapacitySource, Steps: []releaseProofRow{row, {releaseStep: sweep, Status: proofPassed}}}
			err = verifyHardwareReceipt(receipt, []releaseStep{step, sweep}, "", "", true)
			if passed := tc.want == proofPassed; (err == nil) != passed || !passed && !errors.Is(err, errFakeDriftUnproven) {
				t.Errorf("the release gate says %v", err)
			}
		})
	}
	// A passing comparison can't override a failed rest step.
	d := hardwarePlatformDriver(t, 3, 0)
	evidenceMake(t, d, "#!/bin/sh\ncat <<'END'\n"+restPassLog+"END\nexit 1\n")
	if row, err := runHardwareStep(t.Context(), d, step); err == nil || row.Status == proofPassed {
		t.Errorf("a failed rest passed: %+v", row)
	}
}

func judgedDriver(t *testing.T, id string, change func(*releaseProofRow)) (*hardwareReleaseDriver, releaseSequence) {
	t.Helper()
	d, s := evidenceDriver(t)
	t.Setenv("REAL_API_KUBE_CONTEXT", "")
	t.Setenv("REAL_API_VERSION", "v1.3.3")
	d.progress.Receipt.APIVersion = "v1.3.3"
	d.progress.RestRunID = id
	d.progress.Receipt.Steps = passedRows(d.steps)
	for i := range d.progress.Receipt.Steps {
		if d.progress.Receipt.Steps[i].Step == stepRest {
			change(&d.progress.Receipt.Steps[i])
		}
	}
	d.do[judgeFakeDrift] = "1"
	if err := writeHardwareJSON(filepath.Join(s.proof, hardwareProgressFile), d.progress); err != nil {
		t.Fatal(err)
	}
	return d, s
}

func TestJudgingTheRecordingsAgainChangesOnlyTheirVerdict(t *testing.T) {
	d, s := judgedDriver(t, "rapi-hw-42", func(rest *releaseProofRow) { rest.FakeDrift = proofFailed })
	d.do["RUN_ID"] = "rapi-hw-42"
	receipt := filepath.Join(s.proof, hardwareProofFile)
	evidenceMake(t, d, "#!/bin/sh\necho \"$2\" >>$RELEASE_PROOF_DIR/calls\nexit 1\n")
	if err := d.judgeFakeDrift(t.Context()); err == nil {
		t.Error("a comparison that failed again passed")
	}
	if _, err := os.Stat(receipt); err == nil {
		t.Error("a failed comparison wrote a receipt")
	}
	// The saved pass for rest remains visible during the comparison and after an
	// interrupted comparison.
	s.write(t, hardwareRecordFixture, `{"runs":[{"id":"rapi-hw-42","fake_drift":"PASS"}]}`)
	evidenceMake(t, d, "#!/bin/sh\necho \"$2\" >>$RELEASE_PROOF_DIR/calls\ncat $RELEASE_PROOF_DIR/hardware-progress.json >$RELEASE_PROOF_DIR/during\n")
	if err := d.judgeFakeDrift(t.Context()); err != nil {
		t.Fatal(err)
	}
	var progress hardwareProgress
	if err := json.Unmarshal(readFile(t, filepath.Join(s.proof, hardwareProgressFile)), &progress); err != nil {
		t.Fatal(err)
	}
	var during hardwareProgress
	if err := json.Unmarshal(readFile(t, filepath.Join(s.proof, "during")), &during); err != nil {
		t.Fatal(err)
	}
	for i, row := range passedRows(d.steps) {
		if len(during.Receipt.Steps) != len(d.steps) || during.Receipt.Steps[i].Status != row.Status {
			t.Fatalf("the comparison took back a result: %+v", during.Receipt.Steps)
		}
	}
	if want := passedRows(d.steps); !slices.Equal(progress.Receipt.Steps, want) {
		t.Errorf("rows %+v, want %+v", progress.Receipt.Steps, want)
	}
	if _, err := os.Stat(receipt); err != nil {
		t.Errorf("no receipt: %v", err)
	}
	if calls := string(readFile(t, filepath.Join(s.proof, "calls"))); calls != targetFakeDrift+"\n"+targetFakeDrift+"\n" {
		t.Errorf("ran %q, want the comparison alone", calls)
	}
}

func TestJudgingNeedsARestThatPassed(t *testing.T) {
	d, s := judgedDriver(t, "", func(rest *releaseProofRow) { rest.Status = proofFailed })
	evidenceMake(t, d, "#!/bin/sh\necho started >$RELEASE_PROOF_DIR/started\n")
	if err := d.judgeFakeDrift(t.Context()); err == nil || !strings.Contains(err.Error(), "rest hasn't passed") {
		t.Errorf("judged a failed rest: %v", err)
	}
	if _, err := os.Stat(filepath.Join(s.proof, "started")); err == nil {
		t.Error("started the comparison")
	}
}
