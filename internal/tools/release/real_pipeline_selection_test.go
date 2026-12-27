package main

import (
	"os/exec"
	"strings"
	"testing"
)

func TestRealPipelineSelectionExcludesFailedCreate(t *testing.T) {
	t.Parallel()
	for _, target := range []string{"testacc-pipeline-real", "testacc-real"} {
		for _, selector := range []string{"", "RUN=^TestAccPipeline_CreateFails"} {
			args := []string{"-n", target, "ACC_REAL_CONFIRM=hardware.invalid", "K0RDENT_ENDPOINT=https://hardware.invalid"}
			if selector != "" {
				args = append(args, selector)
			}
			cmd := exec.Command("make", args...)
			cmd.Dir = "../../.."
			output, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("dry-run %s: %v\n%s", target, err, output)
			}
			if !strings.Contains(string(output), "-skip '^TestAccPipeline_CreateFails\\z'") {
				t.Errorf("%s selector %q does not exclude failed create:\n%s", target, selector, output)
			}
		}
	}
}
