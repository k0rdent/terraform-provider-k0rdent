package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestReleaseJudgeRejectsNoSelectedRun(t *testing.T) {
	d, s := judgedDriver(t, "rapi-hw-2", func(rest *releaseProofRow) { rest.FakeDrift = proofFailed })
	evidenceMake(t, d, "#!/bin/sh\nexit 0\n")
	if err := d.judgeFakeDrift(t.Context()); err == nil || !strings.Contains(err.Error(), "set RUN_ID") {
		t.Errorf("want a request to select a run, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(s.proof, hardwareProofFile)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("want no receipt, stat returned %v", err)
	}
}

type typedProbeLandscape struct {
	landscape
	casesToRun []hardwareCase
}

func (l *typedProbeLandscape) cases(context.Context, releaseStep) ([]hardwareCase, error) {
	return l.casesToRun, nil
}

func (*typedProbeLandscape) capacity(context.Context, bool) (hardwareCapacity, error) {
	return hardwareCapacity{Budget: 3, Pools: []hardwarePoolCapacity{
		{MachineType: "cpu", Required: 1, Free: 1},
		{MachineType: "gpu", Required: 1, Free: 1},
		{MachineType: "fpga", Required: 1, Free: 1},
	}}, nil
}

func TestFirstCaseReservesItsMachineType(t *testing.T) {
	testMachineAdmission(t, []hardwareCase{
		{name: "first", nodes: 1, machines: machineCounts{"gpu": 1}},
		{name: "second", nodes: 1, machines: machineCounts{"gpu": 1}},
	}, 10*time.Second)
}

func TestAdmissionRequiresSerialGrowthByMachineType(t *testing.T) {
	testMachineAdmission(t, []hardwareCase{
		{name: "first", nodes: 1, peak: 2, machines: machineCounts{"gpu": 1}, growth: machineCounts{"cpu": 1}},
		{name: "second", nodes: 1, peak: 2, machines: machineCounts{"cpu": 1}, growth: machineCounts{"gpu": 1}},
	}, 10*time.Second)
}

func TestAdmissionAllowsGrowthInEitherOrder(t *testing.T) {
	testMachineAdmission(t, []hardwareCase{
		{name: "first", nodes: 1, peak: 2, machines: machineCounts{"gpu": 1}, growth: machineCounts{"cpu": 1}},
		{name: "second", nodes: 1, peak: 2, machines: machineCounts{"cpu": 1}, growth: machineCounts{"fpga": 1}},
	}, 0)
}

func testMachineAdmission(t *testing.T, cases []hardwareCase, wantGap time.Duration) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		const hold = 10 * time.Second
		var starts [2]time.Time
		for i := range cases {
			cases[i].run = func(context.Context) (string, error) {
				starts[i] = time.Now()
				<-time.After(hold)
				return "", nil
			}
		}
		land := &typedProbeLandscape{casesToRun: cases}
		if row, err := runHardwareStep(t.Context(), land, coreStep); err != nil || row.Status != proofPassed {
			t.Fatalf("run status %q, error %v", row.Status, err)
		}
		if gap := starts[1].Sub(starts[0]); gap != wantGap {
			t.Errorf("second case started %s after the first, want %s", gap, wantGap)
		}
	})
}
