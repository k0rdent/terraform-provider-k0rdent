package main

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

const (
	secondProjectSetting = "REAL_API_SECOND_PROJECT_CHECKS"
	secondProjectOnKind  = "kind"
)

// checksLeftToKind reads the setting for a landscape whose credential can't use
// a second project. The receipt carries the answer, and the run skips a check
// only if its receipt names it.
func checksLeftToKind(e env) ([]string, error) {
	switch e[secondProjectSetting] {
	case "":
		return nil, nil
	case secondProjectOnKind:
		if e[pipelineScopeProject] != "" {
			return nil, fmt.Errorf("unset %s or %s. With a second project the checks run on hardware", secondProjectSetting, pipelineScopeProject)
		}
		return testmatrix.SecondProjectChecks(), nil
	default:
		return nil, fmt.Errorf("set %s to %s or leave it unset", secondProjectSetting, secondProjectOnKind)
	}
}

// leftToKind is whether this run's receipt leaves a check to the kind run. The
// test that shares one cluster on hardware holds the same check.
func (d *hardwareReleaseDriver) leftToKind(name string) bool {
	return len(d.progress.Receipt.ProvenOnKind) != 0 &&
		(slices.Contains(d.progress.Receipt.ProvenOnKind, name) || name == testmatrix.PipelineNewClusterTest+"/"+testmatrix.SharedScopeProject)
}

// provenSecondProjectChecks picks the second project checks from the cases that
// a kind pipeline passed.
func provenSecondProjectChecks(passed []string) []string {
	return slices.DeleteFunc(testmatrix.SecondProjectChecks(), func(name string) bool { return !slices.Contains(passed, name) })
}

func (r releaseReceipt) verifyLeftToKind() error {
	switch {
	case len(r.SecondProject) != 0:
		return errors.New("the hardware receipt cannot list what kind passed")
	case len(r.ProvenOnKind) != 0 && !slices.Equal(r.ProvenOnKind, testmatrix.SecondProjectChecks()):
		return fmt.Errorf("the hardware receipt leaves %s to kind. It can leave only these checks, both together: %s",
			strings.Join(r.ProvenOnKind, ", "), strings.Join(testmatrix.SecondProjectChecks(), ", "))
	}
	return nil
}

// verifyKindProof checks that kind passed what the hardware run left to it, on
// every CLI and on the same API version. Both receipts already match the tag's
// tree.
func (r releaseReceipt) verifyKindProof(kind releaseReceipt, clis []string) error {
	if len(r.ProvenOnKind) == 0 {
		return nil
	}
	if r.APIVersion == "" || kind.APIVersion != r.APIVersion {
		return fmt.Errorf("the hardware receipt leaves checks to kind for API %q, and the kind receipt is for API %q", r.APIVersion, kind.APIVersion)
	}
	for _, cli := range clis {
		for _, check := range r.ProvenOnKind {
			if !slices.Contains(kind.SecondProject, releaseStep{cli, check}) {
				return fmt.Errorf("the hardware receipt leaves a check to kind, and kind on %s didn't pass %s", cli, check)
			}
		}
	}
	return nil
}

func (r releaseReceipt) kindNotes() string {
	if len(r.ProvenOnKind) == 0 {
		return ""
	}
	return fmt.Sprintf("## Checks proven on kind, not on hardware\n\nThe hardware run had no second project. These passed on kind, from the same source and on API %s.\n\n    %s\n\n",
		r.APIVersion, strings.Join(r.ProvenOnKind, "\n    "))
}
