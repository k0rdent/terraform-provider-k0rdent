package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/publictext"
)

const (
	pendingExtras = "hardware-extra-progress.json"
	// extraCLITests runs the extra set, after the required set if that hasn't
	// finished yet.
	extraCLITests = "EXTRA_CLI_TESTS"
	// extraFailureNotes names a file that says what each failed extra test was.
	extraFailureNotes = "EXTRA_FAILURE_NOTES"
)

// extraProofRow stores the latest result for an extra test. Failures counts
// failed attempts. Even if a retry passes, publication remains blocked until
// Note describes the failure.
type extraProofRow struct {
	releaseStep
	Status   string `json:"status"`
	Failures int    `json:"failures,omitempty"`
	Note     string `json:"note,omitempty"`
}

type extraFailureNote struct {
	releaseStep
	Reason string `json:"reason"`
}

func (row extraProofRow) needsNote() bool {
	return (row.Status != proofPassed || row.Failures > 0) && strings.TrimSpace(row.Note) == ""
}

func isExtraTest(step string) bool {
	return step == stepSmoke || strings.HasPrefix(step, pipelineTestPrefix)
}

// hardwareExtraSteps repeats the separate hardware tests on every CLI version
// but the required set's own.
func hardwareExtraSteps(clis []string) []releaseStep {
	var steps []releaseStep
	for _, cli := range clis {
		if cli != hardwareTerraform {
			steps = append(steps, releaseStep{cli, stepSmoke})
		}
	}
	for _, cli := range clis {
		for _, test := range extraPipelineTests {
			if cli != hardwareTerraform {
				steps = append(steps, releaseStep{cli, test})
			}
		}
	}
	return steps
}

func extraTestsWanted(e env) (bool, error) {
	switch e[extraCLITests] {
	case "", "0":
		return false, nil
	case "1":
		return true, nil
	default:
		return false, fmt.Errorf("set %s to 1 to run the extra tests, or leave it out", extraCLITests)
	}
}

// verifyExtraRows accepts a partial set of extra results. Tests that haven't
// run don't block release. Failed tests block it until a note describes the
// failure.
func verifyExtraRows(rows []extraProofRow, known []releaseStep, rulesRoot string) error {
	seen := map[releaseStep]bool{}
	for _, row := range rows {
		switch {
		case !slices.Contains(known, row.releaseStep):
			return fmt.Errorf("hardware receipt has unknown extra test %q %q", row.CLI, row.Step)
		case seen[row.releaseStep]:
			return fmt.Errorf("hardware receipt has duplicate extra test %s", stageName(row.releaseStep))
		case row.Status != proofPassed && row.Status != proofFailed:
			return fmt.Errorf("extra test %s has status %q", stageName(row.releaseStep), row.Status)
		case row.needsNote():
			return fmt.Errorf("extra test %s failed. Record what it was with %s before publishing", stageName(row.releaseStep), extraFailureNotes)
		}
		seen[row.releaseStep] = true
		if row.Note == "" {
			continue
		}
		if err := checkPublicReason(rulesRoot, "extra test "+stageName(row.releaseStep), row.Note); err != nil {
			return err
		}
	}
	return nil
}

func checkPublicReason(rulesRoot, subject, reason string) error {
	rules, err := publictext.Load(os.DirFS(cmp.Or(rulesRoot, ".")))
	if err != nil {
		return fmt.Errorf("load release notes public text rules: %w", err)
	}
	switch {
	case strings.TrimSpace(reason) == "" || strings.ContainsFunc(reason, func(r rune) bool { return !unicode.IsPrint(r) }):
		return fmt.Errorf("%s needs a single-line public reason", subject)
	case rules.HasMatch("release-notes", reason):
		return fmt.Errorf("%s has a reason that fails the public text check", subject)
	}
	return nil
}

// extraReport lists every extra test as passed, failed, or not run.
func extraReport(rows []extraProofRow, known []releaseStep) string {
	var report strings.Builder
	report.WriteString("\nExtra tests on the other CLI versions. The release proof doesn't need them.\n\n")
	for _, step := range known {
		status, detail := "not run", ""
		if i := slices.IndexFunc(rows, func(row extraProofRow) bool { return row.releaseStep == step }); i >= 0 {
			row := rows[i]
			status = row.Status
			switch {
			case row.needsNote():
				detail = ". It failed and blocks publishing until " + extraFailureNotes + " says what it was"
			case row.Note != "":
				detail = ". Its failure is recorded: " + row.Note
			}
		}
		fmt.Fprintf(&report, "  %-8s %s%s\n", status, stageName(step), detail)
	}
	return report.String()
}

// extraNotes is what the release notes say about failed extra tests.
func extraNotes(rows []extraProofRow) string {
	var notes strings.Builder
	for _, row := range rows {
		if row.Note == "" {
			continue
		}
		if notes.Len() == 0 {
			notes.WriteString("## Extra hardware tests that failed\n\n")
		}
		fmt.Fprintf(&notes, "    %s %s - %s\n", row.CLI, row.Step, row.Note)
	}
	return notes.String()
}

// finishedProof reads the receipt of a required set that passed in full. The
// previous results stay private until the extra tests have swept again.
func (d *hardwareReleaseDriver) finishedProof() (releaseReceipt, error) {
	if err := d.checkSource(); err != nil {
		return releaseReceipt{}, err
	}
	raw, err := os.ReadFile(filepath.Join(d.directory, pendingExtras))
	if errors.Is(err, os.ErrNotExist) {
		raw, err = os.ReadFile(filepath.Join(d.directory, hardwareProofFile))
	}
	if err != nil {
		return releaseReceipt{}, fmt.Errorf("read the finished hardware proof: %w", err)
	}
	receipt, err := decodeReleaseReceipt(raw)
	if err != nil {
		return releaseReceipt{}, fmt.Errorf("decode the finished hardware proof: %w", err)
	}
	if receipt.CapacitySource != d.progress.Receipt.CapacitySource {
		return releaseReceipt{}, errors.New("the finished hardware proof used a different capacity source")
	}
	if !slices.Equal(receipt.ProvenOnKind, d.progress.Receipt.ProvenOnKind) {
		return releaseReceipt{}, fmt.Errorf("the finished hardware proof used another %s", secondProjectSetting)
	}
	if !samePrevious(receipt.Set, d.progress.Receipt.Set) || receipt.Tree != d.progress.Receipt.Tree || receipt.GoVersion != d.progress.Receipt.GoVersion {
		return releaseReceipt{}, errors.New("the finished hardware proof is for a different tree or Go version")
	}
	if err := verifyHardwareReceipt(receipt, d.steps, "", "", false); err != nil {
		return releaseReceipt{}, fmt.Errorf("the extra tests start only after the required set passed: %w", err)
	}
	return receipt, nil
}

// A required run would publish a receipt without the unfinished extra results.
func (d *hardwareReleaseDriver) requireFinishedExtras() error {
	_, err := os.Lstat(filepath.Join(d.directory, pendingExtras))
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil
	case err != nil:
		return err
	default:
		return errors.New("the extra tests still need their sweep. Resume them first with env -u FROM -u HARDWARE_OVERRIDE_FILE -u JUDGE_FAKE_DRIFT make test-hardware-release EXTRA_CLI_TESTS=1")
	}
}

// requiredSetFinished is whether this directory already holds the proof of a
// passed required set from the same landscape.
func (d *hardwareReleaseDriver) requiredSetFinished() (bool, error) {
	if _, err := os.Lstat(filepath.Join(d.directory, hardwareProofFile)); errors.Is(err, os.ErrNotExist) {
		if _, pendingErr := os.Lstat(filepath.Join(d.directory, pendingExtras)); pendingErr != nil {
			if errors.Is(pendingErr, os.ErrNotExist) {
				return false, nil
			}
			return false, pendingErr
		}
	}
	if err := d.loadProgress(); err != nil {
		return false, err
	}
	_, err := d.finishedProof()
	// A proof that waits for hardware goes back to the required set.
	return err == nil, nil
}

// runExtraTests runs what the extra set has left, side by side like the
// required steps. Tests that haven't run go before those that failed, so one
// that keeps failing can't hold up the others. The early deletes go last.
func (d *hardwareReleaseDriver) runExtraTests(ctx context.Context) error {
	receipt, err := d.finishedProof()
	if err != nil {
		return err
	}
	left := d.remainingExtras(receipt)
	acceptedWaits, err := d.performExtras(ctx, &receipt, left)
	fmt.Fprint(d.report, extraReport(receipt.Extra, d.extra))
	if err != nil {
		return err
	}
	left = slices.DeleteFunc(d.remainingExtras(receipt), func(step releaseStep) bool { return acceptedWaits[step] })
	if len(left) != 0 {
		return fmt.Errorf("%d extra tests still need hardware. When enough servers are available, run make test-hardware-release EXTRA_CLI_TESTS=1 FROM=", len(left))
	}
	return nil
}

func (d *hardwareReleaseDriver) remainingExtras(receipt releaseReceipt) []releaseStep {
	var fresh, again []releaseStep
	for _, step := range d.extra {
		i := slices.IndexFunc(receipt.Extra, func(row extraProofRow) bool { return row.releaseStep == step })
		switch {
		case i < 0:
			fresh = append(fresh, step)
		case receipt.Extra[i].Status != proofPassed:
			again = append(again, step)
		}
	}
	return append(fresh, again...)
}

func (d *hardwareReleaseDriver) performExtras(ctx context.Context, receipt *releaseReceipt, left []releaseStep) (map[releaseStep]bool, error) {
	pending := filepath.Join(d.directory, pendingExtras)
	proof := filepath.Join(d.directory, hardwareProofFile)
	_, pendingErr := os.Stat(pending)
	if len(left) == 0 && errors.Is(pendingErr, os.ErrNotExist) {
		return nil, nil
	}
	if err := beginExtraProof(proof, pending, pendingErr); err != nil {
		return nil, err
	}
	var waiting error
	acceptedWaits := make(map[releaseStep]bool)
	acceptWait := d.do[acceptWaitingHardware] == "1"
	run := hardwareRun{runner: d, report: d.report, ledger: &d.ledger, journal: func(row releaseProofRow, cause error) error {
		delete(acceptedWaits, row.releaseStep)
		if qualifiesForHardwareWait(row) {
			if acceptWait {
				acceptedWaits[row.releaseStep] = true
			} else {
				waiting = errors.Join(waiting, fmt.Errorf("%s is waiting for hardware. %s", stageName(row.releaseStep), row.Reason))
			}
		}
		return d.recordExtra(receipt, row, cause)
	}}
	if pendingErr == nil { // an earlier attempt didn't get to its sweep
		if err := d.cleanUpEarlier(ctx); err != nil {
			return nil, err
		}
	}
	previous := slices.Clone(receipt.Extra)
	run.confirmReleases(ctx)
	early := slices.DeleteFunc(slices.Clone(left), func(step releaseStep) bool { return !deletesWhileCreating(step) })
	run.perform(ctx, slices.DeleteFunc(slices.Clone(left), deletesWhileCreating), "")
	run.retryUnproven(ctx)
	run.performEarlyDeletes(ctx, early)
	run.confirmReleases(ctx)
	err := run.sweep(ctx, releaseStep{hardwareTerraform, stepSweep})

	if d.progress.Receipt.APIVersion != "" {
		if versionErr := d.checkAPIVersion(ctx); versionErr != nil {
			receipt.Extra = retainExtraFailures(previous, receipt.Extra)
			return nil, errors.Join(err, versionErr, writeHardwareJSON(pending, *receipt))
		}
	}
	if run.swept {
		if sourceErr := d.checkSource(); sourceErr != nil {
			return nil, sourceErr
		}
		err = errors.Join(err, os.Rename(pending, proof))
	}
	if waiting != nil && err == nil {
		waiting = fmt.Errorf("%w\nWhen enough servers are available, run make test-hardware-release EXTRA_CLI_TESTS=1 FROM=. "+
			"Rerun with %s=1 to accept the wait, or continue the release with the saved required proof", waiting, acceptWaitingHardware)
	}
	return acceptedWaits, errors.Join(err, waiting)
}

// retainExtraFailures keeps the prior results when the runner couldn't
// confirm the API version. New failures still need release notes after a
// passing retry.
func retainExtraFailures(previous, attempted []extraProofRow) []extraProofRow {
	for _, row := range attempted {
		if row.Failures == 0 {
			continue
		}
		i := slices.IndexFunc(previous, func(old extraProofRow) bool { return old.releaseStep == row.releaseStep })
		if i < 0 {
			previous = append(previous, extraProofRow{releaseStep: row.releaseStep, Status: proofFailed, Failures: row.Failures})
		} else if row.Failures > previous[i].Failures {
			previous[i].Failures, previous[i].Note = row.Failures, ""
		}
	}
	return previous
}

func beginExtraProof(proof, pending string, pendingErr error) error {
	switch {
	case errors.Is(pendingErr, os.ErrNotExist):
		return os.Rename(proof, pending)
	case pendingErr != nil:
		return pendingErr
	default:
		// Older runners could publish the required receipt while extras were pending.
		return archiveHardwareProof(proof)
	}
}

// recordExtra saves an extra test's result beside the required steps, which it
// leaves alone. A test that waits for hardware or was skipped hasn't run.
func (d *hardwareReleaseDriver) recordExtra(receipt *releaseReceipt, row releaseProofRow, cause error) error {
	if err := d.checkSource(); err != nil {
		return err
	}
	entry := d.journalEntry(row, cause)
	entry.Extra = true
	journalErr := d.appendJournal(entry)
	if row.Step == stepSweep {
		d.keepRow(row)
		return errors.Join(journalErr, writeHardwareJSON(filepath.Join(d.directory, hardwareProgressFile), d.progress))
	}
	if row.WaitingForHardware || row.Status == proofSkipped {
		return journalErr
	}
	i := slices.IndexFunc(receipt.Extra, func(old extraProofRow) bool { return old.releaseStep == row.releaseStep })
	if i < 0 {
		i = len(receipt.Extra)
		receipt.Extra = append(receipt.Extra, extraProofRow{releaseStep: row.releaseStep})
	}
	result := &receipt.Extra[i]
	result.Status = row.Status
	if row.Status != proofPassed {
		// An earlier note doesn't say what this failure was.
		result.Failures, result.Note = result.Failures+1, ""
	}
	return errors.Join(journalErr, writeHardwareJSON(filepath.Join(d.directory, pendingExtras), *receipt))
}

// noteExtraFailures records what failed extra tests were, without running
// anything.
func (d *hardwareReleaseDriver) noteExtraFailures() error {
	if err := d.requireFinishedExtras(); err != nil {
		return err
	}
	if err := d.loadProgress(); err != nil {
		return err
	}
	receipt, err := d.finishedProof()
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(d.do[extraFailureNotes])
	if err != nil {
		return fmt.Errorf("read the extra test notes: %w", err)
	}
	var notes []extraFailureNote
	if err := decodeProofJSON(raw, &notes); err != nil {
		return fmt.Errorf("decode the extra test notes: %w", err)
	}
	for _, note := range notes {
		i := slices.IndexFunc(receipt.Extra, func(row extraProofRow) bool { return row.releaseStep == note.releaseStep })
		if i < 0 || receipt.Extra[i].Failures == 0 {
			return fmt.Errorf("%s has no failure to record", stageName(note.releaseStep))
		}
		if err := checkPublicReason("", "extra test "+stageName(note.releaseStep), note.Reason); err != nil {
			return err
		}
		receipt.Extra[i].Note = note.Reason
	}
	if err := writeHardwareJSON(filepath.Join(d.directory, hardwareProofFile), receipt); err != nil {
		return err
	}
	fmt.Fprint(d.report, extraReport(receipt.Extra, d.extra))
	return nil
}
