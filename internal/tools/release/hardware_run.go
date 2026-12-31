package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"
)

type hardwareJournal func(releaseProofRow, error) error

const sweepDeadline = 70 * time.Minute

// stageName is what FROM and the report call a step. A required step runs once,
// on one CLI, so only an extra test's name says which.
func stageName(step releaseStep) string {
	if isExtraTest(step.Step) {
		return step.Step + " on " + step.CLI
	}
	return step.Step
}

// hardwareTier is 1 for a step that has to pass on hardware and 3 for one that
// may wait for it. The extra tests wait the same way.
func hardwareTier(step releaseStep) int {
	switch {
	case step.Step == stepSweep:
		return 0
	case step.Step == stepEarlyDeletes || slices.Contains(tierOneHardwareStages, upgradeStage(step.Step)):
		return 1
	default:
		return 3
	}
}

// startsEveryRun is whether a resumed run repeats step before it goes on. The
// upgrade is the first step of every run, so an earlier pass doesn't skip it.
func startsEveryRun(step releaseStep) bool {
	return step.Step == stepPreflight || step.Step == stepUpgrade
}

// gateStages controls when other cases can reserve servers. The upgrade
// normally decides. If the previous release can't create a cluster, the
// workflow on a cluster created by this build controls the gate instead.
var gateStages = []string{stepUpgrade, stepPipelineCore}

func hardwareResumeIndex(steps []releaseStep, from string, previous []releaseProofRow) (int, error) {
	if from == stepUpgradeStorage {
		from = stepUpgradeWalkthroughs
	}
	if from == "" || from == stepPreflight {
		return 0, nil
	}
	start := slices.IndexFunc(steps, func(step releaseStep) bool {
		return stageName(step) == from
	})
	if start < 0 {
		return 0, fmt.Errorf("unknown hardware step %q", from)
	}
	for _, step := range steps[:start] {
		if startsEveryRun(step) {
			continue
		}
		old := slices.IndexFunc(previous, func(row releaseProofRow) bool {
			return row.releaseStep == step &&
				(row.Status == proofPassed || row.Status == proofNotProven || qualifiesForHardwareWait(row))
		})
		if old < 0 {
			return 0, fmt.Errorf("resuming at %s requires a complete result for %s", from, stageName(step))
		}
	}
	return start, nil
}

type unprovenStep struct {
	releaseStep
	cause error
}

// hardwareRun is one pass over the schedule. unproven holds the steps whose
// initial cluster create failed. They can run again once their servers return.
type hardwareRun struct {
	previous        []releaseProofRow
	start           int
	swept           bool
	runner          hardwareRunner
	journal         hardwareJournal
	report          io.Writer
	stopped         error
	failed          error
	storageLeftover error
	unproven        []unprovenStep
	ledger          *usageLedger // what earlier steps gave back can still count
}

// schedule runs preflight, then runs steps in parallel as their gates and
// server requirements allow. It retries unproven steps, and the early deletes
// follow once nothing else needs a server. The sweep runs last.
func (r *hardwareRun) schedule(ctx context.Context, steps []releaseStep, from string) error {
	start, err := hardwareResumeIndex(steps, from, r.previous)
	if err != nil {
		return err
	}
	r.start = start
	r.confirmReleases(ctx)
	var together, early []releaseStep
	for index, step := range steps {
		switch {
		case step.Step == stepSweep:
			r.performGated(ctx, together)
			r.retryUnproven(ctx)
			r.performEarlyDeletes(ctx, early)
			r.confirmReleases(ctx)
			return r.sweep(ctx, step)
		case r.alreadyDone(index, step):
		case step.Step == stepPreflight:
			r.perform(ctx, []releaseStep{step}, "")
		case deletesWhileCreating(step):
			early = append(early, step)
		default:
			together = append(together, step)
		}
	}
	return errors.Join(r.stopped, errors.New("hardware schedule omitted sweep"))
}

// alreadyDone is whether a resumed run leaves step to its earlier result. Steps
// run side by side, so one after the resumed step may have passed already.
func (r *hardwareRun) alreadyDone(index int, step releaseStep) bool {
	old := slices.IndexFunc(r.previous, func(row releaseProofRow) bool { return row.releaseStep == step })
	switch {
	case old < 0 || index == r.start || startsEveryRun(step):
		return false
	case index > r.start:
		return r.previous[old].Status == proofPassed
	}
	if row := r.previous[old]; row.Status == proofNotProven {
		cause := errPreviousReleaseCreate
		if row.Reason == unreadyCreateReason {
			cause = errUnreadyCreate
		}
		r.unproven = append(r.unproven, unprovenStep{step, cause})
	}
	return true
}

func (r *hardwareRun) books() *usageLedger {
	if r.ledger == nil {
		r.ledger = &usageLedger{}
	}
	return r.ledger
}

// confirmReleases waits until released servers stop counting against quota. Run
// it on resume and before reporting success so the final case's servers are
// checked too.
func (r *hardwareRun) confirmReleases(ctx context.Context) {
	if r.stopped == nil && r.failed == nil {
		pool := hardwarePool{runner: r.runner, report: r.report, ledger: r.books()}
		r.stopped = pool.drain(ctx)
	}
}

// performGated runs steps side by side behind the gates. A failure past them
// doesn't keep the other steps from running.
func (r *hardwareRun) performGated(ctx context.Context, steps []releaseStep) {
	pool := hardwarePool{runner: r.runner, journal: r.journal, report: r.report, stopped: r.stopped, keepGoing: true, ledger: r.books()}
	for _, gate := range gateStages {
		if slices.ContainsFunc(steps, func(step releaseStep) bool { return step.Step == gate }) {
			pool.gates = append(pool.gates, gate)
		}
	}
	pool.run(ctx, steps)
	r.stopped, r.failed = pool.stopped, pool.failed
	r.storageLeftover = pool.storageLeftover
	r.unproven = append(r.unproven, pool.unproven...)
}

// perform runs steps side by side as far as their servers fit.
func (r *hardwareRun) perform(ctx context.Context, steps []releaseStep, passNote string) {
	pool := hardwarePool{runner: r.runner, journal: r.journal, report: r.report, passNote: passNote, stopped: r.stopped, ledger: r.books()}
	pool.run(ctx, steps)
	r.stopped = pool.stopped
	r.unproven = append(r.unproven, pool.unproven...)
}

// performEarlyDeletes runs the steps that delete a cluster while it's creating,
// one at a time after the main pool. Each could cost another server. Earlier
// failures skip them except for a named volume whose cluster is confirmed gone.
func (r *hardwareRun) performEarlyDeletes(ctx context.Context, steps []releaseStep) {
	r.stopped, r.failed = errors.Join(r.stopped, r.failed), nil
	for _, step := range steps {
		r.confirmReleases(ctx)
		r.perform(ctx, []releaseStep{step}, "")
		if r.stopped == nil {
			r.retryUnproven(ctx)
		}
	}
}

// retryUnproven retries unproven steps after all other steps pass. Any step
// that remains unproven fails the run.
func (r *hardwareRun) retryUnproven(ctx context.Context) {
	pending := r.unproven
	r.unproven = nil
	for i, step := range pending {
		// Skip the retry if another failed step already blocks release.
		r.stopped = errors.Join(r.stopped, r.failed, ctx.Err())
		r.failed = nil
		if r.stopped != nil {
			r.unproven = append(r.unproven, pending[i:]...)
			break
		}
		if errors.Is(step.cause, errUnreadyCreate) {
			fmt.Fprintf(r.report, "Trying %s again after the platform confirmed the cluster was gone.\n", stageName(step.releaseStep))
		}
		r.perform(ctx, []releaseStep{step.releaseStep}, provenLater)
	}
	for _, step := range r.unproven {
		r.stopped = errors.Join(r.stopped, fmt.Errorf("%s is not proven: %w", stageName(step.releaseStep), step.cause))
	}
}

func (r *hardwareRun) sweep(ctx context.Context, step releaseStep) error {
	limit := sweepDeadline
	if driver, ok := r.runner.(*hardwareReleaseDriver); ok {
		var err error
		if limit, err = driver.sweepLimit(); err != nil {
			return err
		}
	}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), limit)
	defer cancel()
	row := releaseProofRow{releaseStep: step, Status: proofPassed, started: time.Now()}
	failure := r.runner.sweep(cleanup, step)
	if r.storageLeftover != nil {
		failure = errors.Join(failure, fmt.Errorf("the platform sweep can't verify the workload volume: %w", r.storageLeftover))
	}
	if failure != nil {
		failure = fmt.Errorf("%s: %w", stageName(step), failure)
		row.Status = proofFailed
	}
	recordErr := r.journal(row, failure)
	r.swept = failure == nil && recordErr == nil
	return errors.Join(r.stopped, r.failed, failure, recordErr)
}
