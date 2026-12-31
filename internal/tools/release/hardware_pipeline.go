package main

import (
	"context"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/hardwareset"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/hardwareturn"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

const (
	stepPipelineCore     = hardwareset.Core
	stepPipelineShared   = hardwareset.Shared
	stepPipelineRecovery = hardwareset.Recovery
	stepPipelineTokens   = hardwareset.Tokens
	stepNetworks         = hardwareset.Networks
	stepPipelineScale    = hardwareset.Scale
	stepEarlyDeletes     = hardwareset.EarlyDeletes
	pipelineTestPrefix   = testmatrix.PipelineTestPrefix
)

// tierOneHardwareStages lists the upgrade and recovery checks that need servers
// and the network checks that can run alongside them. The upgrade gets the
// first server reservation.
var tierOneHardwareStages = []string{
	stepPreflight, stepUpgrade, stepNetworks, stepPipelineCore, stepPipelineShared, stepPipelineRecovery, stepPipelineTokens,
	stepPipelineScale, stepUpgradeWalkthroughs,
}

// hardwareStages lists every required stage but the sweep. The early deletes can
// cost the pool a server, so they come after all other cluster work.
var hardwareStages = slices.Concat(tierOneHardwareStages, []string{stepStorage, stepRest, stepEarlyDeletes})

// turnStages runs these stages in order across the other CLI versions. The
// remaining workflow steps run on hardwareTerraform.
var turnStages = []string{stepStorage, stepRest, stepNetworks, stepUpgradeWalkthroughs}

var hardwarePipelineGroups = map[string][]string{
	stepPipelineCore: {pipelineTestPrefix + "AdoptBeforeDestroy"},
	stepPipelineRecovery: {
		pipelineTestPrefix + "RecoverAfterRunnerLoss",
		pipelineTestPrefix + "RetryWhileCreating",
		pipelineTestPrefix + "RetryAfterCreationSettles",
	},
	stepPipelineShared: {testmatrix.PipelineNewClusterTest},
	stepEarlyDeletes:   {testmatrix.PipelineEarlyDeleteTest},
	// This is the only cluster in this group that starts without a create token.
	stepPipelineScale: {testmatrix.PipelineScaleFromZeroTest},
	stepPipelineTokens: {
		pipelineTestPrefix + "DeleteWithARefusedVersion",
		testmatrix.PipelineReusedNameTest,
		pipelineTestPrefix + "SkipDestroyWhenNoClusterExists",
	},
}

// extraPipelineTests are the separate tests that the extra set repeats on the
// other CLI versions.
var extraPipelineTests = []string{
	pipelineTestPrefix + "AdoptBeforeDestroy",
	testmatrix.PipelineSharedClusterTest,
	pipelineTestPrefix + "RecoverAfterRunnerLoss",
	pipelineTestPrefix + "RetryWhileCreating",
	pipelineTestPrefix + "RetryAfterCreationSettles",
	pipelineTestPrefix + "DeleteWithARefusedVersion",
	testmatrix.PipelineReusedNameTest,
	pipelineTestPrefix + "SkipDestroyWhenNoClusterExists",
	testmatrix.PipelineKilledScaleTest,
	testmatrix.PipelineScaleFromZeroTest,
	testmatrix.PipelineDroppedDeleteTest,
	pipelineTestPrefix + "DeleteWhileCreating",
}

var tokenScopeCases = []string{pipelineTokenScope + "/id", pipelineTokenScope + "/project", pipelineTokenScope + "/region"}
var failedCreateCases = []string{pipelineFailedCreate + "/adopt-destroy", pipelineFailedCreate + "/replace-destroy"}

func validatePipelineGroups(index []string) error {
	groups := map[string]string{
		testmatrix.PipelineUpgradeTest:            stepUpgradeWalkthroughs,
		testmatrix.PipelineOldClusterTest:         stepUpgrade,
		pipelineFailedCreate:                      "kind failed-create recovery",
		testmatrix.PipelineEmptyStateRecoveryTest: "local fake empty-state recovery",
	}
	for name := range testmatrix.MergedCases {
		test, _, _ := strings.Cut(name, "/")
		groups[test] = "a merged test on hardware"
	}
	for _, stage := range hardwareStages {
		for _, name := range hardwarePipelineGroups[stage] {
			// The index names whole tests, and hardware can run one part of them.
			test, _, _ := strings.Cut(name, "/")
			if existing, ok := groups[test]; ok {
				return fmt.Errorf("pipeline case %s is assigned to both %s and %s", test, existing, stage)
			}
			groups[test] = stage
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

// holdsRequestedTest is whether step runs one of the checks that a release has
// to show on real servers whatever else it leaves out.
func holdsRequestedTest(step string) bool {
	return slices.ContainsFunc(hardwarePipelineGroups[step], func(test string) bool {
		return slices.Contains(testmatrix.RequestedTests(), test)
	})
}

// hardwareStepTests is what a step runs of the pipeline suite: a required
// step's group, or the one test an extra step is named after.
func hardwareStepTests(step string) []string {
	if strings.HasPrefix(step, pipelineTestPrefix) {
		return []string{step}
	}
	return hardwarePipelineGroups[step]
}

// deletesWhileCreating is whether a step deletes clusters while they're creating.
func deletesWhileCreating(step releaseStep) bool {
	return slices.ContainsFunc(hardwareStepTests(step.Step), func(test string) bool {
		return slices.Contains(testmatrix.EarlyDeleteTests(), test)
	})
}

func (d *hardwareReleaseDriver) pipelineCases(ctx context.Context, step releaseStep, tests []string) ([]hardwareCase, error) {
	pools, err := d.clusterPools(ctx, d.do["ACC_REAL_CLUSTER_TYPE"])
	if err != nil {
		return nil, err
	}
	var cases []hardwareCase
	for _, test := range tests {
		if slices.Contains(d.progress.Cases[stageName(step)], test) {
			fmt.Fprintf(d.report, "%s already passed on %s in this run.\n", test, step.CLI)
			continue
		}
		c, err := d.pipelineCase(step, test, pools)
		if err != nil {
			return nil, err
		}
		cases = append(cases, c)
	}
	return cases, nil
}

func (d *hardwareReleaseDriver) pipelineCase(step releaseStep, test string, pools []k0rdent.ClusterTypeNodePool) (hardwareCase, error) {
	c, err := d.pipelineReservation(test, pools)
	if err != nil {
		return hardwareCase{}, err
	}
	reserved := c
	job := *d
	c.run = func(ctx context.Context) (string, error) {
		return "", job.runPipelineTest(ctx, step, reserved)
	}
	if err := job.openDesk(&c); err != nil {
		return hardwareCase{}, err
	}
	if usesOtherCLIs(test) {
		job.do[testmatrix.OtherCLIsEnv] = strings.Join(job.otherCLIs(step.CLI), " ")
	}
	return c, nil
}

func (d *hardwareReleaseDriver) pipelineReservation(test string, pools []k0rdent.ClusterTypeNodePool) (hardwareCase, error) {
	machines := machineCounts{}
	nodes, err := pipelineMachines(pools, d.do, test, machines)
	if err != nil {
		return hardwareCase{}, err
	}
	c := hardwareCase{name: test, nodes: nodes, machines: machines}
	if test == testmatrix.PipelineNewClusterTest {
		// It starts without the server that its scale adds.
		c.nodes, c.peak = nodes-1, nodes
		c.growth = machineCounts{}
		for _, pool := range pools {
			if pool.Id == d.do["ACC_REAL_WORKER_POOL"] {
				c.machines.add(pool, -1)
				c.growth.add(pool, 1)
			}
		}
	}
	return c, nil
}

// pipelineStillFits reads the current version without using the scheduling catalog.
func (d *hardwareReleaseDriver) pipelineStillFits(ctx context.Context, reserved hardwareCase) error {
	if reserved.machines == nil || reserved.name == pipelineTestPrefix+"SkipDestroyWhenNoClusterExists" {
		return nil
	}
	now := hardwareReleaseDriver{do: d.do, api: d.api}
	pools, err := now.clusterPools(ctx, d.do["ACC_REAL_CLUSTER_TYPE"])
	if err != nil {
		return fmt.Errorf("size %s again: %w", reserved.name, err)
	}
	current, err := now.pipelineReservation(reserved.name, pools)
	if err != nil {
		return fmt.Errorf("size %s again: %w", reserved.name, err)
	}
	if current.most() > reserved.most() {
		return fmt.Errorf("%w: the cluster type's current version needs %d nodes for %s, and the run set aside %d", errHardwareCapacityInsufficient, current.most(), reserved.name, reserved.most())
	}
	if !reserved.machines.fits(current.machines) || !reserved.growth.fits(current.growth) {
		return fmt.Errorf("%w: the cluster type's current version needs %v to start and %v to grow for %s. The run set aside %v to start and %v to grow",
			errHardwareCapacityInsufficient, current.machines, current.growth, reserved.name, reserved.machines, reserved.growth)
	}
	return nil
}

// openDesk makes the directory where a case asks for servers and says which
// clusters are its own.
func (d *hardwareReleaseDriver) openDesk(c *hardwareCase) error {
	dir, err := os.MkdirTemp(d.directory, "servers-")
	if err != nil {
		return err
	}
	c.desk = &hardwareturn.Desk{Dir: dir}
	c.made = c.desk.Made
	if d.do = maps.Clone(d.do); d.do == nil {
		d.do = env{}
	}
	d.do[hardwareturn.DirEnv] = dir
	return nil
}

// usesOtherCLIs is whether a test has checks for each of the other CLIs.
func usesOtherCLIs(test string) bool {
	return test == testmatrix.PipelineNewClusterTest || test == testmatrix.PipelineEarlyDeleteTest
}

func (d *hardwareReleaseDriver) otherCLIs(own string) []string {
	var paths []string
	for _, cli := range d.clis {
		if cli != own {
			paths = append(paths, d.binary(cli))
		}
	}
	return paths
}

func (d *hardwareReleaseDriver) runPipelineTest(ctx context.Context, step releaseStep, c hardwareCase) error {
	test := c.name
	duration, seconds, outer, err := hardwareTimeout(d.do)
	if err != nil {
		return err
	}
	args := []string{targetPipelineReal, "ACC_REAL_CONFIRM=" + d.do["REAL_API_CONFIRM"],
		"ACC_REAL_PIPELINE_TIMING=1",
		pipelineCreateLimit + "=" + duration,
		pipelineWaitLimit + "=" + seconds,
		pipelineQuotaWait + "=" + serverWait.String(),
		"TESTACC_REAL_PARALLEL=1", "TESTACC_REAL_TIMEOUT=" + outer, terraformBinaryArgument + d.binary(step.CLI),
		pipelineCaseSelector(test)}
	for _, name := range []string{pipelineAnswerWait, pipelineRefusalWait} {
		if limit := d.do[name]; limit != "" { // the tests have a default
			args = append(args, name+"="+limit)
		}
	}
	required := requiredPipelineChecks(test, d.do)
	return d.withScopeProject(ctx, step, required, false, func(d *hardwareReleaseDriver) error {
		if err := d.pipelineStillFits(ctx, c); err != nil {
			return err
		}
		return d.runMake(ctx, step, args, required)
	})
}

// Checks that share a fixture run and resume as one case, but must each pass.
func requiredPipelineChecks(test string, e env) []string {
	switch test {
	case testmatrix.PipelineNewClusterTest, testmatrix.PipelineEarlyDeleteTest:
		var labels []string
		for _, path := range strings.Fields(e[testmatrix.OtherCLIsEnv]) {
			labels = append(labels, testmatrix.CLILabel(path))
		}
		return append([]string{test}, checksOnEveryCLI(test, labels)...)
	case testmatrix.PipelineSharedClusterTest:
		return append([]string{test}, testmatrix.SharedClusterChecks()...)
	case testmatrix.PipelineReusedNameTest:
		return append([]string{test}, testmatrix.ReusedNameChecks()...)
	default:
		return []string{test}
	}
}

// checksOnEveryCLI lists the subtests of a test that usesOtherCLIs.
func checksOnEveryCLI(test string, labels []string) []string {
	if test == testmatrix.PipelineEarlyDeleteTest {
		return testmatrix.EarlyDeleteChecks(labels)
	}
	return testmatrix.NewClusterChecks(labels)
}

func pipelineCaseSelector(name string) string {
	test, subtest, nested := strings.Cut(name, "/")
	selector := "RUN=^" + test + `\z`
	if nested {
		selector += "/^" + subtest + `\z`
	}
	return selector
}
