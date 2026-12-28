package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
)

func checkoutHead() (string, error) {
	return hardwareGit(exec.Command("git", "rev-parse", "--verify", "HEAD"))
}

func (d *hardwareReleaseDriver) checkSource() error {
	if d.progress.Head == "" {
		return nil
	}
	head, err := checkoutHead()
	if err != nil {
		return err
	}
	tree, err := releaseTree("", head)
	if err != nil {
		return err
	}
	if head != d.progress.Head || tree != d.progress.Receipt.Tree {
		return errors.New("hardware checkout HEAD or tree changed")
	}
	if set := d.progress.Receipt.Set; set != nil && set.Since != "" {
		commit, tagErr := (tagValidation{}).tagCommit(set.Since)
		if tagErr != nil || commit != set.PreviousCommit {
			return errors.New("previous release tag changed")
		}
	}
	dirty, err := hardwareGit(exec.Command("git", "status", "--porcelain", "--untracked-files=normal", "--", ".", ":(exclude)ci/real-api/hardware-record.json"))
	if err != nil {
		return err
	}
	if dirty != "" {
		return errors.New("hardware checkout no longer clean")
	}
	return nil
}

func samePrevious(a, b *hardwareSet) bool {
	if a == nil {
		a = &hardwareSet{}
	}
	if b == nil {
		b = &hardwareSet{}
	}
	return a.Since == b.Since && a.PreviousCommit == b.PreviousCommit
}

// childrenGone blocks a resume or sweep while processes from an earlier step
// still run. Terraform can continue creating servers after the runner stops, so
// cleanup could overlap with creation.
func (d *hardwareReleaseDriver) childrenGone() error {
	alive, err := hardwareChildrenAlive(d.directory)
	if err == nil && alive {
		err = errors.New("a process that an earlier step started is still running. Find it with lsof on children.lock in the proof directory, and let it finish or stop it")
	}
	return err
}

func (d *hardwareReleaseDriver) checkResume(progress hardwareProgress) error {
	for name, group := range progress.InFlight {
		if group > 0 && hardwareGroupAlive(group) {
			return fmt.Errorf("%s process group %d is still running", name, group)
		}
	}
	if err := d.childrenGone(); err != nil {
		return err
	}
	if progress.Head != d.progress.Head {
		return errors.New("hardware checkout HEAD changed since the previous attempt")
	}
	if !samePrevious(progress.Receipt.Set, d.progress.Receipt.Set) {
		return fmt.Errorf("previous release tag or commit differs. Resume with the same tags and %s", releaseTypeOption)
	}
	if len(progress.InFlight) > 0 && d.do[hardwareOverrideFile] != "" {
		return errors.New("interrupted run needs a new sweep")
	}
	return d.checkSource()
}

// Persist the invalidation before any work, including provisioning a scope
// project. Only the pool owner changes the set of completed cases.
func (d *hardwareReleaseDriver) startAttempt(step releaseStep) error {
	if err := d.checkSource(); err != nil {
		return err
	}
	if d.owner == nil {
		return nil
	}
	root := d.owner
	root.progressMu.Lock()
	defer root.progressMu.Unlock()
	progress := &root.progress
	progress.Receipt.Steps = slices.DeleteFunc(progress.Receipt.Steps, func(row releaseProofRow) bool {
		return row.Step == stepSweep || row.releaseStep == step && row.Status == proofPassed
	})
	if step.Step == stepRest {
		progress.RestRunID = ""
	}
	return writeHardwareJSON(filepath.Join(root.directory, hardwareProgressFile), progress)
}

func (d *hardwareReleaseDriver) runChild(ctx context.Context, cmd *exec.Cmd, step releaseStep, log string) error {
	if d.owner == nil {
		return runHardwareProcess(ctx, cmd, hardwareInterruptGrace)
	}
	if err := d.startAttempt(step); err != nil {
		return err
	}
	if step.Step == stepSweep {
		var gone error
		testwait.Within(ctx, cmp.Or(d.groupGrace, 30*time.Second), 100*time.Millisecond,
			func(context.Context) bool { gone = d.childrenGone(); return gone == nil })
		if gone != nil {
			return gone
		}
	}
	root := d.owner
	key := filepath.Base(log)
	save := func(group int) error {
		root.progressMu.Lock()
		defer root.progressMu.Unlock()
		if group < 0 {
			delete(root.progress.InFlight, key)
		} else {
			root.progress.InFlight[key] = group
		}
		return writeHardwareJSON(filepath.Join(root.directory, hardwareProgressFile), root.progress)
	}
	if err := save(0); err != nil {
		return err
	}
	var pid int
	err := runTrackedProcess(ctx, cmd, root.directory, func(group int) error { pid = group; return save(group) })
	// Helpers can outlive Make briefly, including after an interrupt.
	if pid > 0 && !testwait.Within(context.WithoutCancel(ctx), cmp.Or(d.groupGrace, 30*time.Second), 100*time.Millisecond,
		func(context.Context) bool { return !hardwareGroupAlive(pid) }) {
		return errors.Join(err, fmt.Errorf("%s process group %d still running", step.Step, pid))
	}
	return errors.Join(err, save(-1))
}

// cleanUpEarlier removes clusters from an interrupted attempt before starting
// new work. The saved list identifies the run's clusters. Their servers stay in
// the ledger until the platform stops counting them against quota.
func (d *hardwareReleaseDriver) cleanUpEarlier(ctx context.Context) error {
	path := d.do[realapi.HardwareSweepNames]
	if path == "" {
		return nil
	}
	if _, err := realapi.ReadHardwareSweep(path, d.do[realapi.HardwareSweepRun], d.do["K0RDENT_ENDPOINT"]); err != nil {
		return fmt.Errorf("read what the earlier attempt created: %w", err)
	}
	limit, err := d.sweepLimit()
	if err != nil {
		return err
	}
	fmt.Fprintln(d.report, "Deleting what the earlier attempt left before anything new starts.")
	cleanup, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	if err := d.sweep(cleanup, releaseStep{hardwareTerraform, stepSweep}); err != nil {
		return fmt.Errorf("delete what the earlier attempt left: %w", err)
	}
	// It can't have had more. The first reading says how many still count.
	d.ledger.giveBack("the earlier attempt", "", mostServers)
	return nil
}

// sweepLimit is how long a sweep may take.
func (d *hardwareReleaseDriver) sweepLimit() (time.Duration, error) {
	_, _, outer, err := hardwareTimeout(d.do)
	if err != nil {
		return 0, err
	}
	timeout, err := time.ParseDuration(outer)
	return timeout + 10*time.Minute, err
}
