package testmatrix

import (
	"path/filepath"
	"slices"
	"strings"
)

// PipelineNewClusterTest uses one cluster created by this build for all checks
// except RequestedTests and EarlyDeleteTests.
const PipelineNewClusterTest = PipelineTestPrefix + "NewReleaseCluster"

// PipelineEarlyDeleteTest deletes clusters while they're creating, one after
// the other.
const PipelineEarlyDeleteTest = PipelineTestPrefix + "EarlyDeletes"

// EarlyDeleteTests lists the hardware tests that delete a cluster while it's
// creating. The platform can lose such a cluster's server, so a hardware run
// starts them after everything else.
func EarlyDeleteTests() []string {
	return []string{PipelineEarlyDeleteTest, PipelineTestPrefix + "DeleteWhileCreating"}
}

// PipelineOldClusterTest runs the upgrade checks for the previous release's
// cluster walkthrough on a single cluster.
const PipelineOldClusterTest = PipelineTestPrefix + "PreviousReleaseCluster"

// OtherCLIsEnv lists the paths of the CLIs that work on the shared cluster
// after the suite's own. Each is <engine>_<version>/<engine>.
const OtherCLIsEnv = "ACC_PIPELINE_OTHER_CLIS"

// RequestedTests lists the five tests a release must run separately on real
// servers. Each needs a cluster that becomes active. Overlapping coverage in
// other tests doesn't count.
func RequestedTests() []string {
	return []string{
		PipelineTestPrefix + "RetryWhileCreating",
		PipelineTestPrefix + "RetryAfterCreationSettles",
		PipelineTestPrefix + "RecoverAfterRunnerLoss",
		PipelineTestPrefix + "DeleteWithARefusedVersion",
		PipelineReusedNameTest,
	}
}

// The new cluster's checks that the shared cluster test doesn't have.
const (
	NewClusterFirstToken  = "new-token-right-after-the-create"
	NewClusterKilledScale = "kill-the-scale-from-zero"
	NewClusterEmptyPool   = "scale-back-to-zero"
	NewClusterDestroy     = "destroy-after-two-lost-answers"
)

// The early delete test's checks. Each has a cluster of its own.
const (
	EarlyDeleteOwn        = "destroy-while-creating"
	EarlyDeleteLostCreate = "lose-the-create-and-destroy-while-creating"
)

// CLILabel names a CLI by the directory it's in, such as tofu_1.13.11.
func CLILabel(path string) string { return filepath.Base(filepath.Dir(path)) }

// NewClusterCLICheck is the check of one other CLI on the new cluster.
func NewClusterCLICheck(cli string) string { return "existing-cluster-on-" + cli }

// EarlyDeleteCLICheck is the early delete by one other CLI.
func EarlyDeleteCLICheck(cli string) string { return "create-and-destroy-on-" + cli }

// EarlyDeleteChecks lists the early delete test's subtests by full name, in the
// order they run. clis are the labels of the other CLIs.
func EarlyDeleteChecks(clis []string) []string {
	names := []string{EarlyDeleteOwn, EarlyDeleteLostCreate}
	for _, cli := range clis {
		names = append(names, EarlyDeleteCLICheck(cli))
	}
	return namedChecks(PipelineEarlyDeleteTest, names)
}

// NewClusterChecks lists the new cluster test's subtests by full name, in the
// order they run. clis are the labels of the other CLIs.
func NewClusterChecks(clis []string) []string {
	var existing []string
	for _, cli := range clis {
		existing = append(existing, NewClusterCLICheck(cli))
	}
	return namedChecks(PipelineNewClusterTest, slices.Concat([]string{
		NewClusterFirstToken, SharedAbsoluteType, SharedMove, SharedOlderCluster, SharedTags, SharedRename, SharedRefusedVersion,
		SharedScopeID, SharedScopeProject, SharedScopeRegion, SharedWrongToken, SharedMissingToken,
	}, existing, []string{
		SharedRecovery,
		// Run the duplicate ID check after reserving servers for scaling so the quota
		// permits a second cluster. Scale last among checks that need an active cluster
		// because the new server may take hours or never become available.
		SharedTakenID, NewClusterKilledScale, NewClusterEmptyPool,
		NewClusterDestroy,
	}))
}

// Each check on the previous release's cluster runs as a subtest.
const (
	OldClusterWorkflow = "token-move-and-adoption"
	OldClusterOriginal = "token-and-move-in-the-original-state"
	OldClusterResize   = UpgradeResize
	OldClusterMove     = "token-and-move-after-the-resize"
	OldClusterDestroy  = "adopt-with-the-state-gone-and-destroy"
	OldClusterOldState = "destroy-from-the-original-state"
)

// OldClusterChecks lists the previous release's cluster test's subtests by full
// name, in the order they run.
func OldClusterChecks() []string {
	return oldCluster(OldClusterWorkflow, OldClusterOriginal, OldClusterResize, OldClusterMove, OldClusterDestroy, OldClusterOldState)
}

func oldCluster(names ...string) []string {
	return namedChecks(strings.Join([]string{PipelineOldClusterTest, "walkthrough", UpgradeClusterWalkthrough, UpgradeOneClusterCase}, "/"), names)
}

// UpgradeOneClusterCase holds the previous release's cluster's checks.
const UpgradeOneClusterCase = "one-cluster"
