package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"
)

type hardwareAction func(context.Context, releaseStep) error
type hardwareJournal func(releaseProofRow, error) error

const sweepDeadline = 70 * time.Minute

func stageName(step releaseStep) string {
	if step.CLI != hardwareTerraform {
		return step.Step + ":" + step.CLI
	}
	return step.Step
}

func hardwareTier(step releaseStep) int {
	switch {
	case step.Step == stepSweep:
		return 0
	case step.Step == stepSmoke:
		return 2
	case step.CLI != hardwareTerraform || step.Step == stepStorage || step.Step == stepRest:
		return 3
	default:
		return 1
	}
}

func hardwareResumeIndex(steps []releaseStep, from string, previous []releaseProofRow) (int, error) {
	if from == "" || from == stepPreflight {
		return 0, nil
	}
	start := slices.IndexFunc(steps, func(step releaseStep) bool {
		return stageName(step) == from
	})
	if start < 0 {
		return 0, fmt.Errorf("unknown hardware step %q", from)
	}
	for _, step := range steps[1:start] {
		old := slices.IndexFunc(previous, func(row releaseProofRow) bool {
			return row.releaseStep == step && (row.Status == proofPassed || qualifiesForHardwareWait(row))
		})
		if old < 0 {
			return 0, fmt.Errorf("resuming at %s requires a complete result for %s", from, stageName(step))
		}
	}
	return start, nil
}

func runHardwareRelease(ctx context.Context, steps []releaseStep, previous []releaseProofRow,
	from string, action hardwareAction, journal hardwareJournal) error {
	start, err := hardwareResumeIndex(steps, from, previous)
	if err != nil {
		return err
	}
	var stopped error
	for index, step := range steps {
		if index > 0 && index < start {
			continue
		}
		if step.Step == stepSweep {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), sweepDeadline)
			row, failure := performHardwareStep(cleanup, step, action)
			cancel()
			return errors.Join(stopped, failure, journal(row, failure))
		}
		if stopped != nil {
			row := releaseProofRow{releaseStep: step, Status: "skipped", Reason: "earlier step failed"}
			stopped = errors.Join(stopped, journal(row, nil))
			continue
		}
		row, failure := performHardwareStep(ctx, step, action)
		journalErr := journal(row, failure)
		if qualifiesForHardwareWait(row) {
			stopped = journalErr
		} else {
			stopped = errors.Join(failure, journalErr)
		}
	}
	return errors.Join(stopped, errors.New("hardware schedule omitted sweep"))
}

func performHardwareStep(ctx context.Context, step releaseStep, action hardwareAction) (releaseProofRow, error) {
	row := releaseProofRow{releaseStep: step, Status: proofPassed}
	if err := ctx.Err(); err != nil {
		row.Status = proofFailed
		return row, err
	}
	if err := action(ctx, step); err != nil {
		row.Status = proofFailed
		if hardwareTier(step) == 3 && (errors.Is(err, errHardwareCapacityInsufficient) || errors.Is(err, errHardwareStorageUnavailable)) {
			row.WaitingForHardware, row.Reason = true, err.Error()
		}
		if errors.Is(err, errHardwareScaleMinimum) {
			row.Reason = err.Error()
		}
		return row, fmt.Errorf("%s: %w", stageName(step), err)
	}
	return row, nil
}
