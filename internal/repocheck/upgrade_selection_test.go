package repocheck

import (
	"strings"
	"testing"
)

func TestUpgradeSelection(t *testing.T) {
	root := repoRoot(t)
	const pipeline = "TestAccPipeline_UpgradeFromPreviousRelease"
	const metadata = "TestAccCluster_UpgradeFromV010KeepsPoolMetadataWithoutRefresh"
	const advance = "TestAccCluster_UpgradeFromV010AfterExternalAdvance"
	for _, cli := range []string{"terraform", "tofu"} {
		for _, target := range []string{"test-fake-upgrade", "upgrade-test-real"} {
			t.Run(target+"/"+cli, func(t *testing.T) {
				cases, mode := pipeline, "upgrade-test UPGRADE_REAL=1"
				args := []string{"-n", target, "UPGRADE_CLIS=" + cli, "TESTACC_HCL=1", "UPGRADE_TEST="}
				if target == "test-fake-upgrade" {
					args = append(args, "UPGRADE_REAL=1")
					cases += "|" + metadata + "|" + advance + "|TestAccKubeconfig_UpgradeMetadata"
					mode = "upgrade-test ACC_REAL_CONFIRM= UPGRADE_REAL=\n"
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

func TestRealUpgradeRejectsFakeMode(t *testing.T) {
	code, out := runReleaseTool(t, repoRoot(t), "make", "-n", "upgrade-test-real", "UPGRADE_REAL=0")
	if code == 0 || !strings.Contains(out, "upgrade-test-real requires UPGRADE_REAL=1") || strings.Contains(out, "go test ./internal/acceptance/ -tags=testmatrix") {
		t.Fatalf("conflicting modes exited %d:\n%s", code, out)
	}
}
