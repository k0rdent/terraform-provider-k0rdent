package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
)

const hardwarePipelineLanes = "REAL_API_PIPELINE_LANES"

// oneClusterCases each hold a single cluster at the configured pool counts, so
// as many can run at once as the free nodes allow. The others scale workers or
// ask for a second cluster, and run alone.
var oneClusterCases = []string{
	pipelineTestPrefix + "RecoverAfterRunnerLoss",
	pipelineTestPrefix + "RetryWhileCreating",
	pipelineTestPrefix + "RetryAfterCreationSettles",
	pipelineTestPrefix + "DeleteWhileCreating",
	pipelineTestPrefix + "TagChangesKeepTheCreateToken",
	pipelineTestPrefix + "MoveToTheKeyedAddress",
	pipelineTestPrefix + "LeaveAReusedNameAlone",
	pipelineTestPrefix + "SavedDestroyLeavesAReusedName",
	pipelineTestPrefix + "TokenToAnOlderCluster",
	pipelineTestPrefix + "RefuseAMissingOrWrongToken",
	pipelineTestPrefix + "DeleteWithARefusedVersion",
	pipelineTestPrefix + "SkipDestroyWhenNoClusterExists",
	pipelineTokenScope + "/id",
	pipelineTokenScope + "/project",
	pipelineTokenScope + "/region",
}

// pipelineLanes is how many one-cluster cases run at once: the requested
// number, or fewer when the landscape has room for fewer clusters.
func (d *hardwareReleaseDriver) pipelineLanes(ctx context.Context) (int, error) {
	raw := d.do[hardwarePipelineLanes]
	if raw == "" {
		return 1, nil
	}
	lanes, err := strconv.Atoi(raw)
	if err != nil || lanes < 1 {
		return 0, fmt.Errorf("%s must be a positive whole number", hardwarePipelineLanes)
	}
	if lanes == 1 {
		return 1, nil
	}
	capacity, err := checkHardwareCapacity(ctx, d.do)
	if err != nil {
		return 0, err
	}
	nodes, err := hardwareStepNodes(ctx, d.do, stepPipelineCore)
	if err != nil {
		return 0, err
	}
	return max(1, min(lanes, int(capacity.Budget/max(1, nodes)))), nil
}

type caseResult struct {
	name string
	err  error
}

// runCases runs a stage's cases that haven't passed yet, and saves each pass so
// a resumed stage doesn't repeat it. After a failure it starts no more cases,
// but lets the ones in flight finish and delete their clusters.
func (d *hardwareReleaseDriver) runCases(ctx context.Context, step releaseStep, cases []string, lanes int, run func(string) error) error {
	stage := stageName(step)
	var together, alone []string
	for _, name := range cases {
		switch {
		case slices.Contains(d.progress.Cases[stage], name):
			fmt.Fprintf(d.report, "%s already passed on %s in this run.\n", name, step.CLI)
		case lanes > 1 && slices.Contains(oneClusterCases, name):
			together = append(together, name)
		default:
			alone = append(alone, name)
		}
	}
	if err := d.runLanes(ctx, stage, step.CLI, together, lanes, run); err != nil {
		return err
	}
	if err := d.runLanes(ctx, stage, step.CLI, alone, 1, run); err != nil {
		return err
	}
	delete(d.progress.Cases, stage)
	return nil
}

func (d *hardwareReleaseDriver) runLanes(ctx context.Context, stage, cli string, cases []string, lanes int, run func(string) error) error {
	results := make(chan caseResult)
	running := 0
	var failed error
	for {
		for running < lanes && len(cases) > 0 && failed == nil && ctx.Err() == nil {
			name := cases[0]
			cases = cases[1:]
			running++
			fmt.Fprintf(d.report, "Run %s on %s.\n", name, cli)
			go func() { results <- caseResult{name, run(name)} }()
		}
		if running == 0 {
			return errors.Join(failed, ctx.Err())
		}
		result := <-results
		running--
		if result.err == nil {
			result.err = d.savePassedCase(stage, result.name)
		}
		if result.err != nil {
			failed = errors.Join(failed, fmt.Errorf("%s: %w", result.name, result.err))
		}
	}
}

func (d *hardwareReleaseDriver) savePassedCase(stage, name string) error {
	if d.progress.Cases == nil {
		d.progress.Cases = map[string][]string{}
	}
	d.progress.Cases[stage] = append(d.progress.Cases[stage], name)
	return writeHardwareJSON(filepath.Join(d.directory, hardwareProgressFile), d.progress)
}

// lockedWriter lets cases that run at once share the report.
type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}
