package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/poolcapacity"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

const hardwareOverrideFile = "HARDWARE_OVERRIDE_FILE"

type hardwareOverride struct {
	Release string                 `json:"release"`
	Steps   []hardwareOverrideStep `json:"steps"`
}

type hardwareOverrideStep struct {
	releaseStep
	Reason string `json:"reason"`
	// Checks are the ones the step holds. The runner fills them in.
	Checks []string `json:"checks,omitempty"`
}

// waivedChecks names every check that an override of step leaves unproven.
func waivedChecks(step releaseStep, clis []string) []string {
	var checks []string
	for _, test := range hardwarePipelineGroups[step.Step] {
		if usesOtherCLIs(test) {
			var labels []string
			for _, cli := range clis {
				if cli != step.CLI {
					labels = append(labels, strings.Replace(cli, "/", "_", 1))
				}
			}
			checks = append(checks, checksOnEveryCLI(test, labels)...)
			continue
		}
		checks = append(checks, requiredPipelineChecks(test, nil)...)
	}
	checks = append(checks, upgradeReleaseCases[step.Step]...)
	if step.Step == stepRest {
		checks = append(checks, testmatrix.HardwarePoolGrowth)
	}
	return checks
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
	overridden := make(map[releaseStep]bool, len(approval.Steps))
	for _, gap := range approval.Steps {
		step := gap.releaseStep
		switch {
		case step.Step == stepSweep:
			return nil, errors.New("the hardware sweep cannot be overridden")
		case upgradeStage(step.Step) == stepUpgrade:
			return nil, errors.New("the hardware upgrade cannot be overridden")
		case holdsRequestedTest(step.Step):
			return nil, fmt.Errorf("%s holds a requested check and cannot be overridden", step.Step)
		case !slices.Contains(scheduled, step):
			return nil, fmt.Errorf("hardware override has unknown step %s %s", step.CLI, step.Step)
		case overridden[step]:
			return nil, fmt.Errorf("hardware override repeats step %s %s", step.CLI, step.Step)
		}
		if err := checkPublicReason(rulesRoot, fmt.Sprintf("hardware override step %s %s", step.CLI, step.Step), gap.Reason); err != nil {
			return nil, err
		}
		overridden[step] = true
	}
	return slices.DeleteFunc(slices.Clone(scheduled), func(step releaseStep) bool { return overridden[step] }), nil
}

func verifyHardwareReceipt(receipt releaseReceipt, scheduled []releaseStep, tag, rulesRoot string, acceptWait bool) error {
	switch receipt.CapacitySource {
	case poolcapacity.QuotaPrometheus, poolcapacity.OrgMachines:
	default:
		return errors.New("the hardware receipt needs a known capacity source")
	}
	if err := receipt.verifyLeftToKind(); err != nil {
		return err
	}
	required := scheduled
	if receipt.Override != nil {
		var err error
		required, err = receipt.Override.requiredSteps(tag, rulesRoot, scheduled)
		if err != nil {
			return err
		}
		acceptWait = false
	}
	required, err := withUpgradeStorage(receipt.Steps, required)
	if err != nil {
		return err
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
		for _, check := range gap.Checks {
			fmt.Fprintf(&notes, "      not checked: %s\n", check)
		}
	}
	return notes.String()
}

func (d *hardwareReleaseDriver) finalizeOverride(ctx context.Context) error {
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
	for i := range approval.Steps {
		approval.Steps[i].Checks = waivedChecks(approval.Steps[i].releaseStep, d.clis)
	}
	receipt := d.progress.Receipt
	if err := d.checkSource(); err != nil {
		return err
	}
	for _, row := range receipt.Steps {
		if row.Status == proofNotProven {
			return fmt.Errorf("%s is not proven and cannot be overridden", row.Step)
		}
	}
	receipt.Override = &approval
	receipt.Steps = slices.DeleteFunc(slices.Clone(receipt.Steps), func(row releaseProofRow) bool {
		return row.Status != proofPassed
	})
	if err := verifyHardwareReceipt(receipt, d.steps, d.do["RELEASE_TAG"], "", false); err != nil {
		return err
	}
	if err := d.checkAPIVersion(ctx); err != nil {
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
