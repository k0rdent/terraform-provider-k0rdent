package testmatrix

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// HardwarePoolGrowth is the real walkthrough result after the growth apply,
// empty replan, state, and Node counts all passed.
const HardwarePoolGrowth = "real/full-everything-pool-grow-worker"

const PipelineTestPrefix = "TestAccPipeline_"
const PipelineUpgradeTest = PipelineTestPrefix + "UpgradeFromPreviousRelease"
const PipelineEmptyStateRecoveryTest = PipelineTestPrefix + "RecoverFailedClusterFromEmptyState"

// PipelineUpgradeScaleTest scales a cluster created by the previous release. It
// runs separately so a delay getting a server can't block PipelineUpgradeTest.
const PipelineUpgradeScaleTest = PipelineTestPrefix + "ScaleAClusterFromThePreviousRelease"

// The upgrade tests' names that the release runner requires in their output.
const (
	UpgradeClusterWalkthrough = "cluster"
	UpgradeWorkflowCase       = "token-adoption-and-destroy"
	UpgradeScaleCase          = "scale-token-move-and-destroy"
	UpgradePartsOff           = "optional-parts-off"
	UpgradeResize             = "resize-without-token"
	UpgradeDestroy            = "destroy-without-token"
	UpgradeScaleCheck         = PipelineUpgradeScaleTest + "/walkthrough/" + UpgradeClusterWalkthrough + "/" + UpgradeScaleCase
	UpgradeFullCheck          = PipelineUpgradeTest + "/walkthrough/full-everything"
)

// PreviousReleaseCreateFailed starts the line an upgrade test logs, with the
// error, when the previous release failed to create its cluster and the
// platform confirms that nothing of it is left. The release runner tries
// again only on this line.
const PreviousReleaseCreateFailed = "the previous release failed to create its cluster, and the leftover is confirmed deleted: "

// UpgradePartialRun is what the upgrade test logs when DIRS left directories
// out, so it didn't check that every resource type of the previous release is
// covered.
const UpgradePartialRun = "coverage not checked: DIRS runs only some directories"

// WorkerPauseTests are the pipeline tests that pause the kind API's workflow
// worker. Nothing else on the stack finishes while one runs.
func WorkerPauseTests() []string {
	return []string{PipelineTestPrefix + "DeleteWhileCreating", PipelineTestPrefix + "RetryWhileCreating"}
}

// PipelineSharedClusterTest runs the checks that only refuse something, or
// change nothing on a server, on one cluster. On hardware it's the release
// proof for cases in MergedCases.
const PipelineSharedClusterTest = PipelineTestPrefix + "SharedCluster"

// PipelineReusedNameTest checks both ways a run can meet a cluster that reused
// a name, with one original and one replacement. On hardware it's the release
// proof for the two separate cases in MergedCases.
const PipelineReusedNameTest = PipelineTestPrefix + "ReusedName"

// PipelineKilledScaleTest interrupts a pool resize, finishes it on retry, and
// empties the pool when reservations permit. On affected API versions, the pool
// starts with one worker and the provider must refuse growth after it empties.
// On hardware this test covers two cases in MergedCases. It also checks that a
// cluster created from a pinned version stays bound to it.
const PipelineKilledScaleTest = PipelineTestPrefix + "KilledScaleFromZero"

// The separate cases that PipelineKilledScaleTest stands for on hardware.
const (
	PipelineKilledUpdateTest  = PipelineTestPrefix + "KilledUpdate"
	PipelineScaleFromZeroTest = PipelineTestPrefix + "ScalesAnEmptyPoolUpAndBackToZero"
)

// PipelineDroppedDeleteTest needs a separate cluster on hardware. The shared
// cluster can be destroyed only once, and its DELETE already tests a 504
// response.
const PipelineDroppedDeleteTest = pipelineUnansweredWrite + "/delete-drop"

const pipelineUnansweredWrite = PipelineTestPrefix + "UnansweredWrite"

// The reused name test's checks, each a subtest.
const (
	ReusedSaveDestroy  = "save-a-destroy"
	ReusedLeaveAlone   = "leave-the-replacement-alone"
	ReusedApplyDestroy = "apply-the-saved-destroy"
)

// The shared cluster test's checks, each a subtest.
const (
	SharedAbsoluteType   = "absolute-cluster-type"
	SharedMove           = "move-to-the-keyed-address"
	SharedOlderCluster   = "new-token-on-an-older-cluster"
	SharedRecovery       = "recover-with-the-new-token"
	SharedTags           = "tag-changes-keep-the-token"
	SharedRename         = "unanswered-rename"
	SharedScopeID        = "token-scope-id"
	SharedScopeProject   = "token-scope-project"
	SharedScopeRegion    = "token-scope-region"
	SharedWrongToken     = "wrong-token"
	SharedMissingToken   = "missing-token"
	SharedRefusedVersion = "refused-version"
	SharedTakenID        = "taken-id"
	SharedDestroy        = "adopt-and-destroy"
)

// MergedCases maps each separate test that a hardware run leaves out to the
// checks that hold its assertions there. The fake and kind run both.
var MergedCases = map[string][]string{
	PipelineSharedClusterTest:                                newCluster(SharedAbsoluteType, SharedMove, SharedOlderCluster, SharedTags, SharedRename, SharedRefusedVersion, SharedTakenID, SharedRecovery, SharedScopeID, SharedScopeProject, SharedScopeRegion, SharedWrongToken, SharedMissingToken, NewClusterDestroy),
	PipelineTestPrefix + "MoveToTheKeyedAddress":             newCluster(SharedMove, NewClusterDestroy),
	PipelineTestPrefix + "TokenToAnOlderCluster":             newCluster(NewClusterFirstToken, SharedOlderCluster, SharedRecovery, NewClusterDestroy),
	PipelineTestPrefix + "TagChangesKeepTheCreateToken":      append(newCluster(SharedTags, NewClusterDestroy), PipelineReusedNameTest),
	PipelineTestPrefix + "CreateTokenChecksProjectAndRegion": newCluster(SharedScopeID, SharedScopeProject, SharedScopeRegion, NewClusterDestroy),
	PipelineTestPrefix + "RefuseAMissingOrWrongToken":        newCluster(SharedWrongToken, SharedMissingToken),
	PipelineTestPrefix + "TakenIDSecondState":                newCluster(SharedTakenID, NewClusterDestroy),
	pipelineUnansweredWrite + "/patch-503":                   newCluster(SharedRename, NewClusterDestroy),
	pipelineUnansweredWrite + "/delete-504":                  newCluster(NewClusterDestroy),
	PipelineDroppedDeleteTest:                                newCluster(NewClusterDestroy),
	PipelineTestPrefix + "DeleteWhileCreating":               namedChecks(PipelineEarlyDeleteTest, []string{EarlyDeleteOwn}),
	PipelineTestPrefix + "LeaveAReusedNameAlone":             reusedChecks(ReusedLeaveAlone),
	PipelineTestPrefix + "SavedDestroyLeavesAReusedName":     reusedChecks(ReusedSaveDestroy, ReusedApplyDestroy),
	PipelineKilledUpdateTest:                                 append(newCluster(NewClusterKilledScale), HardwarePoolGrowth),
	PipelineKilledScaleTest:                                  slices.Concat(newCluster(NewClusterKilledScale, NewClusterEmptyPool), namedChecks(PipelineEarlyDeleteTest, []string{EarlyDeleteOwn}), oldCluster(OldClusterDestroy)),
	PipelineUpgradeScaleTest:                                 OldClusterChecks(),
}

// SecondProjectChecks lists the two checks of a separate kind run that look for
// a cluster from a second project. PipelineNewClusterTest holds the same check
// on hardware.
func SecondProjectChecks() []string {
	return append([]string{PipelineTestPrefix + "CreateTokenChecksProjectAndRegion/project"}, sharedChecks(SharedScopeProject)...)
}

func newCluster(names ...string) []string { return namedChecks(PipelineNewClusterTest, names) }

// SharedClusterChecks lists the shared cluster test's subtests by full name, in
// the order they run.
func SharedClusterChecks() []string {
	return sharedChecks(SharedAbsoluteType, SharedMove, SharedOlderCluster, SharedTags, SharedRename, SharedRefusedVersion, SharedTakenID,
		SharedRecovery, SharedScopeID, SharedScopeProject, SharedScopeRegion, SharedWrongToken, SharedMissingToken, SharedDestroy)
}

// ReusedNameChecks lists the reused name test's subtests in execution order.
func ReusedNameChecks() []string {
	return reusedChecks(ReusedSaveDestroy, ReusedLeaveAlone, ReusedApplyDestroy)
}

func reusedChecks(names ...string) []string {
	return namedChecks(PipelineReusedNameTest, names)
}

func sharedChecks(names ...string) []string {
	return namedChecks(PipelineSharedClusterTest, names)
}

func namedChecks(parent string, names []string) []string {
	checks := make([]string, 0, len(names))
	for _, name := range names {
		checks = append(checks, parent+"/"+name)
	}
	return checks
}

var pipelineRow = regexp.MustCompile("^[|][ \t]*([^|]+?)[ \t]*[|][ \t]*\x60(" + PipelineTestPrefix + "[[:alnum:]_]+)\x60[ \t]*[|]$")

// PipelineTests reads the acceptance cases in the workflow coverage table.
func PipelineTests(doc string) ([]string, error) {
	const header = "\n| Workflow step | Acceptance test |\n| --- | --- |\n"
	_, table, ok := strings.Cut(doc, header)
	if !ok {
		return nil, errors.New("TESTING.md is missing the pipeline workflow coverage table")
	}
	table, _, _ = strings.Cut(table, "\n\n")
	var names []string
	for line := range strings.SplitSeq(table, "\n") {
		match := pipelineRow.FindStringSubmatch(line)
		if match == nil || strings.TrimSpace(match[1]) == "" {
			return nil, fmt.Errorf("TESTING.md's pipeline workflow row needs a step and a named acceptance test: %s", line)
		}
		names = append(names, match[2])
	}
	slices.Sort(names)
	return slices.Compact(names), nil
}
