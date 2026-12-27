package repocheck

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"go.yaml.in/yaml/v3"
)

// The final CI job is the merge gate. A job it doesn't need can fail without
// failing that gate.
func TestCIJobNeedsEveryJob(t *testing.T) {
	t.Parallel()
	workflow, err := os.ReadFile(filepath.Join(repoRoot(t), ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Jobs map[string]struct {
			Needs []string `yaml:"needs"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(workflow, &doc); err != nil {
		t.Fatalf("parse ci.yml: %v", err)
	}
	ci, ok := doc.Jobs["ci"]
	if !ok {
		t.Fatal("ci.yml has no ci job")
	}
	for _, name := range slices.Sorted(maps.Keys(doc.Jobs)) {
		if name != "ci" && !slices.Contains(ci.Needs, name) {
			t.Errorf("ci.needs doesn't include %s", name)
		}
	}
}

func TestCIConcurrencySeparatesNonPullRequestRuns(t *testing.T) {
	t.Parallel()
	workflow, err := os.ReadFile(filepath.Join(repoRoot(t), ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Concurrency struct {
			Group            string `yaml:"group"`
			CancelInProgress string `yaml:"cancel-in-progress"`
		} `yaml:"concurrency"`
	}
	if err := yaml.Unmarshal(workflow, &doc); err != nil {
		t.Fatalf("parse ci.yml: %v", err)
	}
	const group = `${{ github.workflow }}-${{ github.event_name == 'pull_request' && format('pr-{0}', github.event.pull_request.number) || github.run_id }}`
	if doc.Concurrency.Group != group {
		t.Errorf("concurrency.group is %q, want %q so every non-pull-request run has its own group", doc.Concurrency.Group, group)
	}
	const cancel = `${{ github.event_name == 'pull_request' }}`
	if doc.Concurrency.CancelInProgress != cancel {
		t.Errorf("concurrency.cancel-in-progress is %q, want %q", doc.Concurrency.CancelInProgress, cancel)
	}
}

// A public repository checks the signature of every commit on every event.
// Only a private copy skips the step, since its work reaches the public
// repository as new signed squash commits.
func TestCISignatureStepRunsInEveryPublicEvent(t *testing.T) {
	t.Parallel()
	workflow, err := os.ReadFile(filepath.Join(repoRoot(t), ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Jobs map[string]struct {
			Steps []struct {
				Name string `yaml:"name"`
				If   string `yaml:"if"`
				Run  string `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(workflow, &doc); err != nil {
		t.Fatalf("parse ci.yml: %v", err)
	}
	const want = `${{ !github.event.repository.private }}`
	found := 0
	for name, job := range doc.Jobs {
		for _, step := range job.Steps {
			if step.Run != `go run ./internal/tools/release signatures "$RANGE"` {
				continue
			}
			found++
			if step.If != want {
				t.Errorf("job %s step %q runs when %q, want %q so a public repository checks every event", name, step.Name, step.If, want)
			}
		}
	}
	if found != 1 {
		t.Fatalf("ci.yml has %d signature steps, want 1", found)
	}
}
