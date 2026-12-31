package repocheck

import (
	"strings"
	"testing"
)

func TestUpgradeSelection(t *testing.T) {
	root := repoRoot(t)
	const upgrade = "TestAccPipeline_UpgradeFromPreviousRelease"
	const pipeline = upgrade + "|TestAccPipeline_ScaleAClusterFromThePreviousRelease"
	const metadata = "TestAccCluster_UpgradeFromV010KeepsPoolMetadataWithoutRefresh"
	const addedPool = "TestAccCluster_UpgradeFromV010AddsAnExistingPoolWithoutRefresh"
	const advance = "TestAccCluster_UpgradeFromV010AfterExternalAdvance"
	for _, cli := range []string{"terraform", "tofu"} {
		for _, target := range []string{"upgrade-test", "test-fake-upgrade", "upgrade-test-real"} {
			t.Run(target+"/"+cli, func(t *testing.T) {
				cases, mode := pipeline, "upgrade-test UPGRADE_REAL=1"
				args := []string{"-n", target, "UPGRADE_CLIS=" + cli, "TESTACC_HCL=1", "UPGRADE_TEST="}
				switch target {
				case "upgrade-test":
					args = append(args, "UPGRADE_REAL=")
					mode = "ACC_REAL_CONFIRM= TESTACC_HCL=0 UPGRADE_TEST=1"
				case "test-fake-upgrade":
					args = append(args, "UPGRADE_REAL=1")
					mode = "upgrade-test ACC_REAL_CONFIRM= UPGRADE_REAL=\n"
				}
				if target != "upgrade-test-real" {
					cases += "|" + metadata + "|" + addedPool + "|" + advance + "|TestAccKubeconfig_UpgradeMetadata|TestAccOldCluster_AFailedCheckHidesNoOther|TestAccRowWithoutUID_FromTheReleaseWarnsOfAnotherObject" +
						"|TestAccCluster_UpgradeFromV010KeepsADoubtfulCreate|TestAccCluster_UpgradeFromV010StillReplaces" +
						"|TestAccCluster_UpgradeFromV010LeavesAnotherClusterAlone|TestAccCluster_UpgradeFromV010WithoutAnAnswerDeletesNothing" +
						"|TestAccNetwork_EVPNDHCPUpgradeFromV010|TestAccNetwork_PublishedInfiniBandRollbackToV010|TestAccPlanKnown_PreviousRelease"
				}
				code, out := runReleaseTool(t, root, "make", args...)
				if code != 0 {
					t.Fatalf("dry run exited %d:\n%s", code, out)
				}
				for _, want := range []string{mode, "command -v " + cli, "UPGRADE_TEST=1", "TF_ACC=1", "go test ./internal/acceptance/ -tags=testmatrix", "-run '^(" + cases + ")$'"} {
					if !strings.Contains(out, want) {
						t.Errorf("missing %q in dry run:\n%s", want, out)
					}
				}
				if strings.Count(out, "go test ./internal/acceptance/ -tags=testmatrix") != 1 || strings.Contains(out, "testacc-hcl") {
					t.Errorf("expected one acceptance command:\n%s", out)
				}
			})
		}
	}
}

// A hardware run's steps each name one test and the directories it applies.
func TestRealUpgradeSelectsOneTestAndItsDirectories(t *testing.T) {
	const scale = "TestAccPipeline_ScaleAClusterFromThePreviousRelease"
	code, out := runReleaseTool(t, repoRoot(t), "make", "-n", "upgrade-test-real", "UPGRADE_CLIS=terraform",
		"UPGRADE_RUN="+scale, "DIRS=cluster", "UPGRADE_EXCEPT=full")
	if code != 0 {
		t.Fatalf("dry run exited %d:\n%s", code, out)
	}
	for _, want := range []string{"-run '^(" + scale + ")$'", "DIRS='cluster'", "UPGRADE_EXCEPT='full'"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in dry run:\n%s", want, out)
		}
	}
}

func TestRealUpgradeRejectsFakeMode(t *testing.T) {
	code, out := runReleaseTool(t, repoRoot(t), "make", "-n", "upgrade-test-real", "UPGRADE_REAL=0")
	if code == 0 || !strings.Contains(out, "upgrade-test-real requires UPGRADE_REAL=1") || strings.Contains(out, "go test ./internal/acceptance/ -tags=testmatrix") {
		t.Fatalf("conflicting modes exited %d:\n%s", code, out)
	}
}
