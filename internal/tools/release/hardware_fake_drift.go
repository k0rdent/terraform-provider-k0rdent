package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
)

const (
	// judgeFakeDrift compares rest's saved recordings again and runs no step.
	judgeFakeDrift  = "JUDGE_FAKE_DRIFT"
	targetFakeDrift = "real-api-fake-drift"
)

var errFakeDriftUnproven = errors.New("the comparison of the fake with the hardware has no pass")

func (r releaseProofRow) restProven() bool {
	return r.PoolGrowth == proofPassed && r.FakeDrift == proofPassed && r.verifyClusterTypeUpgrade() == nil
}

// restComparison reads the verdict and the ID printed by realapi hardware in
// this attempt's log. A missing or skipped comparison doesn't count as a pass.
func restComparison(log io.ReadSeeker) (verdict, runID string, err error) {
	if _, err := log.Seek(0, io.SeekStart); err != nil {
		return "", "", err
	}
	ambiguous := false
	lines := bufio.NewScanner(log)
	lines.Buffer(make([]byte, 64<<10), 4<<20)
	for lines.Scan() {
		line := lines.Text()
		if run, ok := strings.CutPrefix(line, "   run "); ok {
			if id, _, ok := strings.Cut(run, ", results in "); ok && realapi.ValidHardwareRunID(id) {
				ambiguous = ambiguous || runID != "" && runID != id
				runID = id
			}
		}
		fields := strings.Fields(line)
		if len(fields) < 3 || fields[1] != "fake" || fields[2] != "drift" {
			continue
		}
		switch fields[0] {
		case "PASS":
			if verdict == "" {
				verdict = proofPassed
			}
		case "FAIL", "SKIP":
			verdict = proofFailed
		}
	}
	if ambiguous {
		runID = ""
	}
	return verdict, runID, lines.Err()
}

// judgeFakeDrift repeats the comparison and changes that one result. With every
// step proven it writes the receipt that the run couldn't.
func (d *hardwareReleaseDriver) judgeFakeDrift(ctx context.Context) error {
	if d.do["FROM"] != "" {
		return fmt.Errorf("unset FROM with %s=1. It runs no hardware step", judgeFakeDrift)
	}
	if err := d.restoreProgress(""); err != nil {
		return err
	}
	rows := d.progress.Receipt.Steps
	i := slices.IndexFunc(rows, func(row releaseProofRow) bool { return row.Step == stepRest })
	if i < 0 || rows[i].Status != proofPassed {
		return errors.New("rest hasn't passed in this proof directory, so there's no recording to judge")
	}
	id := d.do["RUN_ID"]
	expected := d.progress.RestRunID
	if !realapi.ValidHardwareRunID(expected) {
		return errors.New("the passing rest step in this proof has no recorded hardware run ID")
	}
	if id != expected {
		return fmt.Errorf("set RUN_ID=%s to judge the passing rest step in this proof (got %q)", expected, id)
	}
	if err := requireUnusedProof(d.directory, hardwareProofFile); err != nil {
		return err
	}
	// Rechecking the comparison doesn't rerun rest, so the saved result for rest
	// remains valid.
	job := *d
	job.owner = nil
	failure := job.runMake(ctx, rows[i].releaseStep, []string{targetFakeDrift,
		terraformBinaryArgument + d.binary(rows[i].CLI), "RUN_ID=" + id}, nil)
	failure = errors.Join(failure, realapi.RequireHardwareComparisonPass(".", id))
	rows[i].FakeDrift = proofFailed
	if failure == nil {
		rows[i].FakeDrift = proofPassed
	}
	if err := errors.Join(failure, writeHardwareJSON(filepath.Join(d.directory, hardwareProgressFile), d.progress)); err != nil {
		return err
	}
	if err := verifyHardwareReceipt(d.progress.Receipt, d.steps, "", "", true); err != nil {
		return fmt.Errorf("the comparison passed, and the run isn't complete yet: %w", err)
	}
	if err := d.checkAPIVersion(ctx); err != nil {
		return err
	}
	return writeReleaseReceipt(d.directory, d.progress.Receipt)
}
