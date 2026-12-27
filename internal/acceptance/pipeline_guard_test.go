package acceptance

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Plant a bad CLI result and require the pipeline to stop for that reason.
func TestPipelineRejectsUnsafeAdoption(t *testing.T) {
	const mode = "K0RDENT_TEST_ADOPT_FIXTURE"
	if fixture := os.Getenv(mode); fixture != "" {
		dir := t.TempDir()
		stub := filepath.Join(dir, "terraform")
		const script = `#!/bin/sh
if [ "$1" = show ]; then
  echo '{"format_version":"1.2","resource_changes":[{"mode":"managed","address":"k0rdent_kubernetes_cluster.test[\"one\"]","change":{"actions":["update"],"importing":{"id":"one"}}}]}'
fi
`
		if err := os.WriteFile(stub, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		p := &pipelineRun{cliRun: &cliRun{t: t, dir: dir, terraform: stub}, name: "one", token: "fixture-token", recorder: &pipelineRecorder{}}
		if fixture == "import" {
			p.adopt()
		} else {
			// All three methods ran earlier. The new command never locks.
			p.backend = &pipelineStateBackend{methods: map[string][]string{"/one": {"LOCK", "GET", "UNLOCK"}}}
			p.expect(0, fixture, "-input=false")
		}
		return
	}
	t.Parallel()
	for fixture, want := range map[string]string{"import": "unexpected import", "plan": "plan did not lock", "apply": "apply did not lock"} {
		cmd := exec.Command(os.Args[0], "-test.run=^TestPipelineRejectsUnsafeAdoption$")
		cmd.Env = append(quietEnviron(), "TF_ACC=", mode+"="+fixture)
		if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), want) {
			t.Errorf("%s: expected failure containing %q, got %v\n%s", fixture, want, err, out)
		}
	}
}
