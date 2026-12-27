package main

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"unicode"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/publictext"
)

const hardwareOverrideFile = "HARDWARE_OVERRIDE_FILE"

type hardwareOverride struct {
	Release string                 `json:"release"`
	Steps   []hardwareOverrideStep `json:"steps"`
}

type hardwareOverrideStep struct {
	releaseStep
	Reason string `json:"reason"`
}

func (approval *hardwareOverride) requiredSteps(tag, rulesRoot string, scheduled []releaseStep) ([]releaseStep, error) {
	if tag == "" {
		return nil, errors.New("set RELEASE_TAG to verify a hardware override")
	}
	if !semver.MatchString(tag) || approval.Release != tag {
		return nil, fmt.Errorf("hardware override for %q does not match release %q", approval.Release, tag)
	}
	if len(approval.Steps) == 0 {
		return nil, errors.New("hardware override needs at least one step and reason")
	}
	rules, err := publictext.Load(os.DirFS(cmp.Or(rulesRoot, ".")))
	if err != nil {
		return nil, fmt.Errorf("load release notes public text rules: %w", err)
	}
	overridden := make(map[releaseStep]bool, len(approval.Steps))
	for _, gap := range approval.Steps {
		step := gap.releaseStep
		switch {
		case step.Step == stepSweep:
			return nil, errors.New("the hardware sweep cannot be overridden")
		case !slices.Contains(scheduled, step):
			return nil, fmt.Errorf("hardware override has unknown step %s %s", step.CLI, step.Step)
		case overridden[step]:
			return nil, fmt.Errorf("hardware override repeats step %s %s", step.CLI, step.Step)
		case strings.TrimSpace(gap.Reason) == "" || strings.ContainsFunc(gap.Reason, func(r rune) bool { return !unicode.IsPrint(r) }):
			return nil, fmt.Errorf("hardware override step %s %s needs a single-line public reason", step.CLI, step.Step)
		case rules.HasMatch("release-notes", gap.Reason):
			return nil, fmt.Errorf("hardware override step %s %s has a reason that fails the public text check", step.CLI, step.Step)
		}
		overridden[step] = true
	}
	return slices.DeleteFunc(slices.Clone(scheduled), func(step releaseStep) bool { return overridden[step] }), nil
}

func verifyHardwareReceipt(receipt releaseReceipt, scheduled []releaseStep, tag, rulesRoot string, acceptWait bool) error {
	required := scheduled
	if receipt.Override != nil {
		var err error
		required, err = receipt.Override.requiredSteps(tag, rulesRoot, scheduled)
		if err != nil {
			return err
		}
		acceptWait = false
	}
	if err := verifyReceiptSteps(proofHardware, receipt.Steps, required, acceptWait); err != nil {
		return err
	}
	return verifyHardwareReceiptOrder(receipt.Steps, required)
}

func (approval *hardwareOverride) releaseNotes() string {
	if approval == nil {
		return ""
	}
	var notes strings.Builder
	fmt.Fprintf(&notes, "## Hardware checks overridden for %s\n\n", approval.Release)
	for _, gap := range approval.Steps {
		fmt.Fprintf(&notes, "    %s %s - %s\n", gap.CLI, gap.Step, gap.Reason)
	}
	return notes.String()
}

func (d *hardwareReleaseDriver) finalizeOverride() error {
	if d.do["FROM"] != "" {
		return errors.New("unset FROM to finalize the saved run with a hardware override")
	}
	if err := d.restoreProgress(""); err != nil {
		return err
	}
	raw, err := os.ReadFile(d.do[hardwareOverrideFile])
	if err != nil {
		return fmt.Errorf("read hardware override: %w", err)
	}
	var approval hardwareOverride
	if err := decodeProofJSON(raw, &approval); err != nil {
		return fmt.Errorf("decode hardware override: %w", err)
	}
	receipt := d.progress.Receipt
	receipt.Override = &approval
	receipt.Steps = slices.DeleteFunc(slices.Clone(receipt.Steps), func(row releaseProofRow) bool {
		return row.Status != proofPassed
	})
	if err := verifyHardwareReceipt(receipt, d.steps, d.do["RELEASE_TAG"], "", false); err != nil {
		return err
	}
	if err := d.preservePreviousHardwareProof(""); err != nil {
		return err
	}
	if err := writeReleaseReceipt(d.directory, receipt); err != nil {
		return err
	}
	fmt.Fprint(d.report, receipt.Override.releaseNotes())
	return nil
}
