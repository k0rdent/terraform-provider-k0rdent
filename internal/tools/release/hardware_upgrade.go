package main

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/hardwareset"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

const (
	stepUpgradeWalkthroughs = hardwareset.UpgradeWalkthroughs

	// proofNotProven marks a step that couldn't test this build because the
	// previous release failed to create the cluster. The step doesn't count as a
	// pass.
	proofNotProven  = "not proven"
	notProvenReason = "The previous release didn't create its cluster, so this build wasn't tested."
	provenLater     = "Passed when it was tried again at the end of the run."

	previousReleaseTries = 3
	targetUpgradeReal    = "upgrade-test-real"
	targetUpgradeKind    = "test-kind-upgrade"
	stageKindUpgrade     = "kind upgrade"

	releaseUpgradeRun = "UPGRADE_RUN="
	upgradeCluster    = testmatrix.UpgradeClusterWalkthrough
	upgradeNetwork    = "network"
	// upgradeElsewhere are the directories that other steps apply. The full
	// example's own is checked on the same cluster as full-everything.
	upgradeElsewhere = upgradeCluster + " full " + upgradeNetwork
)

var errPreviousReleaseCreate = errors.New("the previous release didn't create its cluster")

func isUpgradeStep(step string) bool {
	return step == stepUpgradeWalkthroughs || upgradeStage(step) == stepUpgrade
}

// upgradeStage is the step whose tests step runs. An upgrade from another
// supported release runs what the first step does.
func upgradeStage(step string) string {
	if strings.HasPrefix(step, upgradeFromPrefix) {
		return stepUpgrade
	}
	return step
}

// hardwareUpgradeSelection selects upgrade checks for a hardware step. The
// first step runs the cluster directory's recovery and scale tests. A later
// step runs the full example. The network directory needs no servers.
func hardwareUpgradeSelection(step string) []string {
	run, dirs, except, oneFull := testmatrix.PipelineUpgradeTest, "", "", ""
	switch upgradeStage(step) {
	case stepUpgrade:
		run, dirs = testmatrix.PipelineOldClusterTest, upgradeCluster
	case stepNetworks:
		dirs = upgradeNetwork
	case stepUpgradeWalkthroughs:
		except, oneFull = upgradeElsewhere, "1"
	}
	selection := []string{releaseUpgradeRun + run, "DIRS=" + dirs, "UPGRADE_EXCEPT=" + except, "UPGRADE_ONE_FULL=" + oneFull}
	if release, ok := strings.CutPrefix(step, upgradeFromPrefix); ok {
		selection = append(selection, "PREVIOUS="+release)
	}
	return selection
}

// upgradeReleaseCases is what each stage's log has to report as passed.
var upgradeReleaseCases = map[string][]string{
	stepUpgrade:  append([]string{testmatrix.PipelineOldClusterTest}, testmatrix.OldClusterChecks()...),
	stepNetworks: {testmatrix.PipelineUpgradeTest + "/walkthrough/" + upgradeNetwork},
	stepUpgradeWalkthroughs: {testmatrix.UpgradeFullCheck, testmatrix.UpgradeFullCheck + "/" + testmatrix.UpgradePartsOff,
		testmatrix.UpgradeFullCheck + "/" + testmatrix.UpgradeDestroy},
	stageKindUpgrade: {upgradeWorkflowCase, upgradeScaleCase},
}

const (
	upgradeWorkflowCase = testmatrix.PipelineUpgradeTest + "/walkthrough/" + upgradeCluster + "/" + testmatrix.UpgradeWorkflowCase
	upgradeScaleCase    = testmatrix.UpgradeScaleCheck
)

func (d *hardwareReleaseDriver) runHardwareUpgrade(ctx context.Context, step releaseStep) error {
	command := append([]string{targetUpgradeReal, "UPGRADE_CLIS=" + d.binary(step.CLI),
		"UPGRADE_REAL_CONFIRM=" + d.do["REAL_API_CONFIRM"], "UPGRADE_KEEP=1"}, hardwareUpgradeSelection(step.Step)...)
	if set := d.progress.Receipt.Set; set != nil && !strings.HasPrefix(step.Step, upgradeFromPrefix) {
		if set.Since == "" || set.PreviousCommit == "" {
			return errors.New("no previous release tag for the hardware upgrade")
		}
		command = append(command, "PREVIOUS="+set.Since)
	}
	_, _, outer, err := hardwareTimeout(d.do)
	if err != nil {
		return err
	}
	command = append(command, strings.Replace(releaseUpgradeTestFlags, "24h", outer, 1), "TF_VAR_worker_counts={}", terraformBinaryArgument+d.binary(step.CLI))
	return d.withPreviousRelease(ctx, step, func() error { return d.runMake(ctx, step, command, nil) })
}

// withPreviousRelease retries only if the previous release failed to create its
// cluster and cleanup confirmed the cluster is gone. Once the cluster exists, a
// failure stops the step without a retry. A retry starts once the deleted
// cluster's servers are free again.
func (d *hardwareReleaseDriver) withPreviousRelease(ctx context.Context, step releaseStep, run func() error) error {
	for try := 1; ; try++ {
		err := run()
		// Trying again at once can't help against a full quota.
		if !errors.Is(err, errPreviousReleaseCreate) || errors.Is(err, errQuotaRefused) {
			return err
		}
		outcome := "Trying again."
		if try == previousReleaseTries {
			outcome = "No tries are left."
		}
		note := fmt.Sprintf("%s try %d of %d: %v. The leftover cluster is confirmed deleted. %s",
			stageName(step), try, previousReleaseTries, err, outcome)
		fmt.Fprintln(d.report, note)
		journalErr := d.appendJournal(hardwareJournalEntry{Tier: hardwareTier(step), CLI: step.CLI, Step: step.Step,
			Status: "previous release create failed", Reason: note, Failure: "previous release", ResultAt: time.Now().UTC()})
		if journalErr != nil {
			// A try that can't be recorded isn't repeated.
			return fmt.Errorf("record the failed try: %w", journalErr)
		}
		if try == previousReleaseTries {
			return fmt.Errorf("%d tries: %w", try, err)
		}
		if short := d.awaitServersBack(ctx); short != nil {
			return errors.Join(err, short)
		}
	}
}

// awaitServersBack waits until every declared server is free. Only a step that
// runs before any other cluster may use it.
func (d *hardwareReleaseDriver) awaitServersBack(ctx context.Context) error {
	for start := time.Now(); ; {
		_, err := d.readCapacity(ctx)
		switch {
		case err == nil:
			return nil
		case ctx.Err() != nil:
			return ctx.Err()
		case beyondRepair(err):
			return err
		case time.Since(start) >= serverWait:
			return fmt.Errorf("the deleted cluster's servers aren't free after %s: %w", serverWait, err)
		}
		if err := pause(ctx, cmp.Or(d.serverPause, capacityRecheck)); err != nil {
			return err
		}
	}
}

// previousReleaseFailure identifies a retryable step only if the log reports
// that the previous release's create failed and left no resources.
// A step that may have left resources behind can't be waived or retried.
func previousReleaseFailure(ctx context.Context, step releaseStep, log io.ReadSeeker, cause error) error {
	if left := leftoverIn(log); left != nil {
		return errors.Join(cause, left)
	}
	if step.Step == stepRest && ctx.Err() == nil {
		return errors.Join(cause, onlyLacksServers(log))
	}
	if upgradeStage(step.Step) != stepUpgrade || ctx.Err() != nil {
		return cause
	}
	var exit *exec.ExitError
	if !errors.As(cause, &exit) || exit.ExitCode() <= 0 || exit.ExitCode() >= 128 {
		return cause
	}
	if _, err := log.Seek(0, io.SeekStart); err != nil {
		return errors.Join(cause, err)
	}
	reason, err := previousReleaseCreateError(log)
	if err != nil || reason == "" {
		return errors.Join(cause, err)
	}
	return fmt.Errorf("%w: %s", errPreviousReleaseCreate, reason)
}

func previousReleaseCreateError(log io.Reader) (string, error) {
	lines := bufio.NewScanner(log)
	lines.Buffer(make([]byte, 64<<10), 4<<20)
	var reason string
	for lines.Scan() {
		if interruptedUpgrade(lines.Text()) {
			return "", nil
		}
		if prefix, found, ok := strings.Cut(lines.Text(), testmatrix.PreviousReleaseCreateFailed); ok && strings.HasSuffix(prefix, ": ") {
			if reason != "" {
				return "", nil
			}
			reason = strings.TrimSpace(found)
		}
	}
	if err := lines.Err(); err != nil {
		return "", fmt.Errorf("read the upgrade output: %w", err)
	}
	return reason, nil
}

func interruptedUpgrade(line string) bool {
	for _, signal := range []string{"signal:", "exit status 137", "exit status 143", "Apply complete!", "Creation complete", "signal killed", "panic:", "fatal error:"} {
		if strings.Contains(line, signal) {
			return true
		}
	}
	return false
}

// releaseLogStage identifies the stage whose checks must appear in a completed
// make target's log. It returns "" if the exit code alone determines success.
func releaseLogStage(step releaseStep, target string) string {
	switch target {
	case targetUpgradeKind:
		return stageKindUpgrade
	case targetPipelineReal, targetPipelineKind, targetSharedKindPipeline:
		return stepPipeline
	case targetUpgradeReal, targetSmokeReal:
		return step.Step
	default:
		return ""
	}
}

// The other walkthroughs still have to pass in full. Only file stores
// can wait for an empty region's first share type.
const stepUpgradeStorage = "upgrade-file-stores"

func (d *hardwareReleaseDriver) recordUpgradeStorage(row releaseProofRow) {
	rows := slices.DeleteFunc(d.progress.Receipt.Steps, func(old releaseProofRow) bool { return old.Step == stepUpgradeStorage })
	if row.Status == proofPassed && row.Reason == realapi.UpgradeStorageSkip {
		wait := failedHardwareRow(releaseStep{row.CLI, stepUpgradeStorage}, fmt.Errorf("%w: %s", errHardwareStorageUnavailable, row.Reason))
		i := slices.IndexFunc(rows, func(r releaseProofRow) bool { return r.Step == stepUpgradeWalkthroughs })
		rows = slices.Insert(rows, i+1, wait)
		fmt.Fprintf(d.report, "%s waits for hardware: %s\n", wait.Step, wait.Reason)
	}
	d.progress.Receipt.Steps = rows
}

func withUpgradeStorage(rows []releaseProofRow, required []releaseStep) ([]releaseStep, error) {
	for _, row := range rows {
		if row.Step != stepUpgradeWalkthroughs || row.Reason != realapi.UpgradeStorageSkip {
			continue
		}
		i := slices.Index(required, row.releaseStep)
		if i < 0 {
			return nil, errors.New("unexpected upgrade walkthrough deferral")
		}
		wait := releaseStep{row.CLI, stepUpgradeStorage}
		if !slices.ContainsFunc(rows, func(r releaseProofRow) bool { return r.releaseStep == wait && qualifiesForHardwareWait(r) }) {
			return nil, errors.New("missing deferred upgrade file stores")
		}
		return slices.Insert(slices.Clone(required), i+1, wait), nil
	}
	return required, nil
}
