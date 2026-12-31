package repocheck

import (
	"encoding/json"
	"os/exec"
	"strings"
	"testing"
)

func TestCIConcurrencySeparatesAllRuns(t *testing.T) {
	t.Parallel()
	doc := readCIWorkflow(t)
	const group = `${{ github.workflow }}-${{ github.run_id }}`
	if doc.Concurrency.Group != group {
		t.Errorf("concurrency.group = %q, want %q so two runs of one PR cannot cancel each other", doc.Concurrency.Group, group)
	}
	if doc.Concurrency.CancelInProgress != "false" {
		t.Errorf("concurrency.cancel-in-progress = %q, want false", doc.Concurrency.CancelInProgress)
	}
}

func TestCIGateRejectsCancelledSelectedJob(t *testing.T) {
	t.Parallel()
	for _, tool := range []string{"bash", "jq"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is required to run the gate script", tool)
		}
	}
	gate := readCIWorkflow(t).Jobs["ci"]
	if gate.If != "always()" || len(gate.Steps) != 1 || gate.Steps[0].If != "" {
		t.Fatal("the CI gate must evaluate job results even after a cancellation")
	}
	results, err := json.Marshal(map[string]any{
		"changes": map[string]string{"result": "success"},
		"lint":    map[string]string{"result": "cancelled"},
	})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", "-e", "-o", "pipefail", "-c", gate.Steps[0].Run)
	cmd.Env = append(cmd.Environ(), "JOB_RESULTS="+string(results), `EXPECTED={"lint":true}`, "FULL=false")
	output, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(output), "lint=cancelled, required=true") {
		t.Fatalf("cancelled job gave %v\n%s", err, output)
	}
}
