package main

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

const (
	stepPipelineCore     = "pipeline-core"
	stepPipelineRecovery = "pipeline-recovery"
	stepPipelineScale    = "pipeline-scale"
	stepPipelineTokens   = "pipeline-tokens"
	pipelineTestPrefix   = testmatrix.PipelineTestPrefix
)

var tierOneHardwareStages = []string{
	stepPreflight, stepPipelineCore, stepUpgrade, stepPipelineRecovery, stepPipelineScale, stepPipelineTokens,
}

var hardwarePipelineGroups = map[string][]string{
	stepPipelineCore: {pipelineTestPrefix + "AdoptBeforeDestroy"},
	stepPipelineRecovery: {
		pipelineTestPrefix + "RecoverAfterRunnerLoss",
		pipelineTestPrefix + "RetryWhileCreating",
		pipelineTestPrefix + "RetryAfterCreationSettles",
		pipelineTestPrefix + "KilledUpdate",
		pipelineTestPrefix + "UnansweredWrite",
		pipelineTestPrefix + "DeleteWhileCreating",
	},
	stepPipelineScale: {pipelineTestPrefix + "ScalesAnEmptyPoolUpAndBackToZero"},
	stepPipelineTokens: {
		pipelineTestPrefix + "TagChangesKeepTheCreateToken",
		pipelineTestPrefix + "MoveToTheKeyedAddress",
		pipelineTestPrefix + "LeaveAReusedNameAlone",
		pipelineTestPrefix + "SavedDestroyLeavesAReusedName",
		pipelineTestPrefix + "TakenIDSecondState",
		pipelineTestPrefix + "TokenToAnOlderCluster",
		pipelineTestPrefix + "RefuseAMissingOrWrongToken",
		pipelineTestPrefix + "DeleteWithARefusedVersion",
		pipelineTestPrefix + "SkipDestroyWhenNoClusterExists",
		pipelineTokenScope,
	},
}

var tokenScopeCases = []string{pipelineTokenScope + "/id", pipelineTokenScope + "/project", pipelineTokenScope + "/region"}
var failedCreateCases = []string{pipelineFailedCreate + "/adopt-destroy", pipelineFailedCreate + "/replace-destroy"}

const earlyHardwareRun = "early hardware bug finding"

func validatePipelineGroups(index []string) error {
	groups := map[string]string{
		testmatrix.PipelineUpgradeTest:            stepUpgrade,
		pipelineFailedCreate:                      "kind failed-create recovery",
		testmatrix.PipelineEmptyStateRecoveryTest: "local fake empty-state recovery",
		testmatrix.PipelineSharedClusterTest:      earlyHardwareRun,
		testmatrix.PipelineKilledScaleTest:        earlyHardwareRun,
		testmatrix.PipelineReusedNameTest:         earlyHardwareRun,
		testmatrix.PipelineNewClusterTest:         earlyHardwareRun,
		testmatrix.PipelineOldClusterTest:         stepUpgrade,
		testmatrix.PipelineUpgradeScaleTest:       stepUpgrade,
	}
	for _, stage := range tierOneHardwareStages {
		for _, name := range hardwarePipelineGroups[stage] {
			if existing, ok := groups[name]; ok {
				return fmt.Errorf("pipeline case %s is assigned to both %s and %s", name, existing, stage)
			}
			groups[name] = stage
		}
	}
	for _, name := range index {
		if _, ok := groups[name]; !ok {
			return fmt.Errorf("pipeline case %s has no release group", name)
		}
		delete(groups, name)
	}
	for name, stage := range groups {
		return fmt.Errorf("pipeline case %s in %s is missing from TESTING.md", name, stage)
	}
	return nil
}

func isHardwarePipeline(stage string) bool {
	return stage == stepPipeline || len(hardwarePipelineGroups[stage]) != 0
}

func hardwarePipelineCases(stage string) []string {
	var cases []string
	for _, group := range tierOneHardwareStages {
		if stage != stepPipeline && stage != group {
			continue
		}
		for _, name := range hardwarePipelineGroups[group] {
			if name == pipelineTokenScope {
				cases = append(cases, tokenScopeCases...)
			} else {
				cases = append(cases, name)
			}
		}
	}
	return cases
}

func (d *hardwareReleaseDriver) runPipeline(ctx context.Context, step releaseStep) error {
	version, _, err := realapi.LandscapeAPIVersion(ctx)
	if err != nil {
		return err
	}
	args := []string{"testacc-pipeline-real", "ACC_REAL_CONFIRM=" + d.do["REAL_API_CONFIRM"],
		"K0RDENT_API_VERSION=" + version, "ACC_REAL_PIPELINE_SCALE_PROBE=0",
		"ACC_REAL_PIPELINE_TIMING=1",
		"ACC_REAL_PIPELINE_CREATE_TIMEOUT=" + cmp.Or(d.do["ACC_REAL_PIPELINE_CREATE_TIMEOUT"], "2h"),
		"ACC_REAL_PIPELINE_WAIT_SECONDS=" + cmp.Or(d.do["ACC_REAL_PIPELINE_WAIT_SECONDS"], "7200"),
		"TESTACC_REAL_PARALLEL=1", "TESTACC_REAL_TIMEOUT=24h", "TF_BIN=" + d.binary(step.CLI)}
	cases := hardwarePipelineCases(step.Step)
	return d.withScopeProject(ctx, step, cases, false, func(d *hardwareReleaseDriver) error {
		return d.runHardwarePipelineCases(ctx, step, args, cases)
	})
}

func (d *hardwareReleaseDriver) runHardwarePipelineCases(ctx context.Context, step releaseStep, args, cases []string) error {
	if step.Step == stepPipeline {
		return d.runMake(ctx, step, append(args, pipelineAcceptanceSelector(cases)), cases)
	}
	lanes, err := d.pipelineLanes(ctx)
	if err != nil {
		return err
	}
	shared := *d
	shared.report = &lockedWriter{w: d.report}
	return shared.runCases(ctx, step, cases, lanes, func(name string) error {
		return shared.runMake(ctx, step, append(slices.Clone(args), pipelineCaseSelector(name)), []string{name})
	})
}

func pipelineCaseSelector(name string) string {
	test, subtest, nested := strings.Cut(name, "/")
	selector := "RUN=^" + test + `\z`
	if nested {
		selector += "/^" + subtest + `\z`
	}
	return selector
}
