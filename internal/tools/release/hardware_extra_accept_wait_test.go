package main

import (
	"slices"
	"strings"
	"testing"
)

func TestExtraRunCanAcceptAHardwareWaitAfterSweeping(t *testing.T) {
	f := newSetsFixture(t)
	if err := f.start(false); err != nil {
		t.Fatal(err)
	}
	f.calls()
	proof := f.receipt()
	f.base.do["ACC_REAL_PIPELINE_NODE_POOL"] = `{"workers":{"node_count":4}}`

	err := f.start(true)
	if err == nil || !strings.Contains(err.Error(), acceptWaitingHardware+"=1") || !strings.Contains(err.Error(), "continue the release with the saved required proof") {
		t.Errorf("waiting extra run gave no working options: %v", err)
	}
	f.calls()
	f.base.do[acceptWaitingHardware] = "1"
	if err := f.start(true); err != nil {
		t.Fatalf("accepting the wait returned %v", err)
	}
	calls := f.calls()
	if len(calls) == 0 || calls[len(calls)-1].Step != stepSweep {
		t.Errorf("accepting the wait skipped the sweep: %v", calls)
	}
	after := f.receipt()
	if after.Record != proof.Record || !slices.Equal(after.Steps, proof.Steps) {
		t.Error("accepting the wait changed the required proof")
	}
}

func TestExtraWaitDecisionStillRequiresAPassingSweep(t *testing.T) {
	f := newSetsFixture(t)
	if err := f.start(false); err != nil {
		t.Fatal(err)
	}
	f.base.do["ACC_REAL_PIPELINE_NODE_POOL"] = `{"workers":{"node_count":4}}`
	f.fail(releaseStep{hardwareTerraform, stepSweep})
	if err := f.start(true); err == nil || !strings.Contains(err.Error(), "is waiting for hardware") ||
		strings.Contains(err.Error(), "continue the release with the saved required proof") {
		t.Errorf("the failed sweep gave unsafe advice: %v", err)
	}
	f.base.do[acceptWaitingHardware] = "1"
	if err := f.start(true); err == nil || !strings.Contains(err.Error(), stepSweep) {
		t.Errorf("accepting a capacity wait hid a failing sweep: %v", err)
	}
}
