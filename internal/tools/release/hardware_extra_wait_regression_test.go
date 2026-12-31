package main

import (
	"slices"
	"strings"
	"testing"
)

func TestExtraRunReportsUnfinishedHardwareWait(t *testing.T) {
	f := newSetsFixture(t)
	if err := f.start(false); err != nil {
		t.Fatal(err)
	}
	proof := f.receipt()
	f.calls()

	// The fake has a cap of three. Ask one extra case to need five servers.
	f.base.do["ACC_REAL_PIPELINE_NODE_POOL"] = `{"workers":{"node_count":4}}`
	err := f.start(true)
	if err == nil || !strings.Contains(err.Error(), "is waiting for hardware") {
		t.Errorf("an extra run with cases waiting for hardware returned %v", err)
	}
	calls := f.calls()
	if len(calls) == 0 || calls[len(calls)-1].Step != stepSweep {
		t.Errorf("the waiting run did not finish with a sweep: %v", calls)
	}
	after := f.receipt()
	if after.Record != proof.Record || !slices.Equal(after.Steps, proof.Steps) {
		t.Error("the extra run changed the required proof")
	}
}
