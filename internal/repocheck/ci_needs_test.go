package repocheck

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// The final CI job is the merge gate. A job it doesn't need can fail without
// failing that gate.
func TestCIJobNeedsEveryJob(t *testing.T) {
	t.Parallel()
	jobs := readCIWorkflow(t).Jobs
	needs := needsList(t, jobs["ci"])
	for _, name := range slices.Sorted(maps.Keys(jobs)) {
		if name != "ci" && !slices.Contains(needs, name) {
			t.Errorf("ci.needs doesn't include %s", name)
		}
	}
}

type ciJob struct {
	Needs   any    `yaml:"needs"`
	If      string `yaml:"if"`
	Outputs struct {
		Jobs    string `yaml:"jobs"`
		Release string `yaml:"release"`
	} `yaml:"outputs"`
	Strategy struct {
		FailFast *bool `yaml:"fail-fast"`
		Matrix   struct {
			Terraform []string `yaml:"terraform"`
			Tofu      []string `yaml:"tofu"`
		} `yaml:"matrix"`
	} `yaml:"strategy"`
	Steps []struct {
		If  string `yaml:"if"`
		Run string `yaml:"run"`
	} `yaml:"steps"`
}

type ciWorkflow struct {
	Jobs map[string]ciJob `yaml:"jobs"`
	On   struct {
		Schedule    []struct{ Cron string } `yaml:"schedule"`
		PullRequest struct {
			Types []string `yaml:"types"`
		} `yaml:"pull_request"`
	} `yaml:"on"`
	Concurrency struct {
		Group            string `yaml:"group"`
		CancelInProgress string `yaml:"cancel-in-progress"`
	} `yaml:"concurrency"`
}

func readCIWorkflow(t *testing.T) ciWorkflow {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var doc ciWorkflow
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

func needsList(t *testing.T, job ciJob) []string {
	t.Helper()
	switch needs := job.Needs.(type) {
	case nil:
		return nil
	case string:
		return []string{needs}
	case []any:
		out := make([]string, 0, len(needs))
		for _, value := range needs {
			name, ok := value.(string)
			if !ok {
				t.Fatalf("non-string needs entry %T", value)
			}
			out = append(out, name)
		}
		return out
	default:
		t.Fatalf("unsupported needs type %T", needs)
		return nil
	}
}

func TestEveryCILeafUsesThePathSelector(t *testing.T) {
	jobs := readCIWorkflow(t).Jobs
	const condition = "needs.changes.result == 'success' && fromJSON(needs.changes.outputs.jobs)['"
	for name, job := range jobs {
		switch name {
		case "changes":
			if job.Outputs.Jobs == "" || job.Outputs.Release == "" {
				t.Error("changes must emit jobs and release outputs")
			}
		case "ci":
			if job.If != "always()" {
				t.Errorf("ci.if = %q, want always()", job.If)
			}
		default:
			if got := needsList(t, job); !slices.Equal(got, []string{"changes"}) {
				t.Errorf("%s.needs = %v, want [changes]", name, got)
			}
			if job.If != condition+name+"']" {
				t.Errorf("%s.if = %q, want the classifier condition", name, job.If)
			}
		}
	}
}

func TestCIPathSelectorFullRunAndReleaseGuards(t *testing.T) {
	doc := readCIWorkflow(t)
	if len(doc.On.Schedule) == 0 {
		t.Error("ci.yml has no nightly full-run schedule")
	}
	for _, tc := range []struct {
		job, run, ifCondition string
		want                  int
	}{
		{job: "release-validation", ifCondition: "needs.changes.outputs.release == 'true'", want: 3},
		{job: "build", run: "make client-check", want: 1},
		{job: "docs", run: "make examples-lint", want: 1},
		{job: "formal", run: "go test ./formal/...", want: 1},
	} {
		got := 0
		for _, step := range doc.Jobs[tc.job].Steps {
			if (tc.run == "" || strings.Contains(step.Run, tc.run)) && (tc.ifCondition == "" || step.If == tc.ifCondition) {
				got++
			}
		}
		if got != tc.want {
			t.Errorf("%s has %d steps matching run %q and if %q, want %d", tc.job, got, tc.run, tc.ifCondition, tc.want)
		}
	}
}

func TestCIReclassifiesEditedPullRequests(t *testing.T) {
	t.Parallel()
	if !slices.Contains(readCIWorkflow(t).On.PullRequest.Types, "edited") {
		t.Error("CI must reclassify a pull request after a base branch edit")
	}
}

func TestCIConcurrencySeparatesNonPullRequestRuns(t *testing.T) {
	t.Parallel()
	doc := readCIWorkflow(t)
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

func TestCIAcceptanceRunsAllPinnedVersions(t *testing.T) {
	t.Parallel()
	jobs := readCIWorkflow(t).Jobs
	for _, id := range []string{"testacc", "testacc-opentofu"} {
		strategy := jobs[id].Strategy
		if strategy.FailFast == nil || *strategy.FailFast {
			t.Errorf("%s must run every leg after a failure", id)
		}
	}
	terraform := slices.Clone(jobs["testacc"].Strategy.Matrix.Terraform)
	slices.Sort(terraform)
	if want := []string{"1.15.5", "1.16.7", "1.17.2"}; !slices.Equal(terraform, want) {
		t.Errorf("Terraform acceptance versions = %v, want %v", terraform, want)
	}
	tofu := slices.Clone(jobs["testacc-opentofu"].Strategy.Matrix.Tofu)
	slices.Sort(tofu)
	if want := []string{"1.12.13", "1.13.11"}; !slices.Equal(tofu, want) {
		t.Errorf("OpenTofu acceptance versions = %v, want %v", tofu, want)
	}
}
