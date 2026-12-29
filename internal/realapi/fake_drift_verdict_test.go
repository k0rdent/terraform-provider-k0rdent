package realapi

import (
	"bytes"
	"strings"
	"testing"
)

func TestJudgingSavedRunsDoesNotClaimAnEmptyVerdictPassed(t *testing.T) {
	repo := newTree(t)
	if err := writeJSON(repo, hwRecordFile, HardwareRecord{Runs: []HardwareRun{
		{ID: "rapi-hw-1", FakeDrift: "PASS"},
		{ID: "rapi-hw-2"},
	}}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	err := judgeSavedRuns(t.Context(), newOutput(&out, &out), repo, nil)
	if err == nil || !strings.Contains(err.Error(), "rapi-hw-2 has no comparison verdict") {
		t.Errorf("want the error for the run without a verdict, got %v", err)
	}
	if strings.Contains(out.String(), "passed") {
		t.Errorf("the judge reported %q with no verdict for rapi-hw-2", out.String())
	}
	out.Reset()
	if err := judgeSavedRuns(t.Context(), newOutput(&out, &out), repo, []string{"rapi-hw-3"}); err == nil ||
		!strings.Contains(err.Error(), "rapi-hw-3 is missing") {
		t.Errorf("want the error for a missing run, got %v", err)
	}
}

func TestJudgingSavedRunsAllowsNothingToRetry(t *testing.T) {
	repo := newTree(t)
	if err := writeJSON(repo, hwRecordFile, HardwareRecord{Runs: []HardwareRun{
		{ID: "rapi-hw-1", FakeDrift: "PASS"},
		{Covered: []string{"k0rdent_subnet"}},
	}}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := judgeSavedRuns(t.Context(), newOutput(&out, &out), repo, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "no saved hardware comparisons to retry") {
		t.Errorf("want a no-work message without a verdict for the legacy row, got %q", out.String())
	}
}
