package main

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/poolcapacity"
)

// requireMachineTypes checks the declared capacity pools for the steps
// that still run. A case whose type is missing can never start.
func (d *hardwareReleaseDriver) requireMachineTypes(ctx context.Context) error {
	pools, err := poolcapacity.ParsePools(d.do["K0RDENT_REGION"], d.do["REAL_API_CAPACITY_POOLS"])
	if err != nil {
		return err
	}
	steps, err := d.machineTypeSteps()
	if err != nil || len(steps) == 0 {
		return err
	}
	var declared []string
	for _, pool := range pools {
		declared = append(declared, pool.MachineType)
	}
	api, err := d.client()
	if err != nil {
		return err
	}
	// Sizing a step saves its capacity reading, which isn't the run's own yet.
	sizing := hardwareReleaseDriver{do: d.do, api: api}
	for _, step := range steps {
		if step.Step == stepNetworks || step.Step == stepSweep {
			continue
		}
		id := stepClusterType(d.do, step.Step)
		if _, err := sizing.clusterPools(ctx, id); err != nil {
			return err
		}
		needs, err := sizing.machineNeeds(ctx, step.Step)
		if err != nil {
			continue // the step reports why it can't be sized
		}
		for _, machine := range slices.Sorted(maps.Keys(needs)) {
			if needs[machine] > 0 && !slices.Contains(declared, machine) {
				return fmt.Errorf("%s creates %s nodes from cluster type %s, and REAL_API_CAPACITY_POOLS only has %s",
					stageName(step), machine, id, strings.Join(declared, ", "))
			}
		}
	}
	return nil
}

func (d *hardwareReleaseDriver) machineTypeSteps() ([]releaseStep, error) {
	if d.do[extraCLITests] == "1" {
		finished, err := d.requiredSetFinished()
		if err != nil {
			return nil, err
		}
		if finished {
			if d.do["FROM"] != "" {
				return nil, nil // runSets reports that the required set already passed
			}
			receipt, err := d.finishedProof()
			if err != nil {
				return nil, err
			}
			return d.remainingExtras(receipt), nil
		}
	}
	from := d.do["FROM"]
	if from == "" {
		return d.steps, nil
	}
	if err := d.loadProgress(); err != nil {
		return nil, err
	}
	previous := d.progress.Receipt.Steps
	start, err := hardwareResumeIndex(d.steps, from, previous)
	if err != nil {
		return nil, err
	}
	run := hardwareRun{start: start, previous: previous}
	var pending []releaseStep
	for index, step := range d.steps {
		if !run.alreadyDone(index, step) {
			pending = append(pending, step)
		}
	}
	for _, step := range run.unproven {
		pending = append(pending, step.releaseStep)
	}
	return pending, nil
}

// machineNeeds are the machine types that a step's clusters use at any time.
func (d *hardwareReleaseDriver) machineNeeds(ctx context.Context, step string) (machineCounts, error) {
	needs := machineCounts{}
	tests := hardwareStepTests(step)
	if isUpgradeStep(step) {
		_, _, err := d.upgradePhases(ctx, step, needs, needs)
		return needs, err
	}
	if len(tests) == 0 {
		_, err := d.stepNodes(ctx, step, needs)
		maps.DeleteFunc(needs, func(_ string, count int64) bool { return count <= 0 })
		return needs, err
	}
	pools, err := d.clusterPools(ctx, stepClusterType(d.do, step))
	if err != nil {
		return nil, err
	}
	for _, test := range tests {
		if _, err := pipelineMachines(pools, d.do, test, needs); err != nil {
			return nil, err
		}
	}
	return needs, nil
}
