package repocheck

import (
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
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
	Needs           any    `yaml:"needs"`
	If              string `yaml:"if"`
	ContinueOnError string `yaml:"continue-on-error"`
	Outputs         struct {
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
		If              string `yaml:"if"`
		Run             string `yaml:"run"`
		Shell           string `yaml:"shell"`
		ContinueOnError string `yaml:"continue-on-error"`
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
		if job.ContinueOnError != "" {
			t.Errorf("%s sets continue-on-error", name)
		}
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
		{job: "fixture-quality", run: "make examples-python-check", want: 1},
		{job: "fixture-quality", run: "make test-hcl-ratchet", want: 1},
		{job: "code-size", run: "make complexity-check", want: 1},
		{job: "code-size", run: "make provider-file-size-check", want: 1},
		{job: "formal", run: "go test ./formal/...", want: 1},
		{job: "test", run: "make test-unit", want: 1},
		{job: "test-slow", run: "make test-unit", ifCondition: "matrix.suite != 'case-tables'", want: 1},
		{job: "test-slow", run: "make test-case-tables", ifCondition: "matrix.suite == 'case-tables'", want: 1},
		{job: "test-sdk", run: "make test-unit", want: 1},
		{job: "testacc", run: "make test-fake-lifecycle TF_BIN=terraform", want: 1},
		{job: "testacc-opentofu", run: "make test-fake-lifecycle TF_BIN=tofu", want: 1},
		{job: "gosec-budget", run: "make nolint-check", want: 1},
		{job: "gosec-budget", run: "make gosec-check", want: 1},
		{job: "gosec-budget", run: "make test-provider-gosec", want: 1},
		{job: "osv", run: "make osv-check", want: 1},
		{job: "osv", run: "make osv-test", want: 1},
		{job: "secrets", run: "make secrets-check", want: 1},
		{job: "secrets", run: "make secrets-test", want: 1},
		{job: "workflow-audit", run: "make zizmor", want: 1},
		{job: "workflow-audit", run: "make zizmor-test", want: 1},
		{job: "real-api-record", run: "make real-api-record-check", ifCondition: "inputs.release_sha != ''", want: 1},
		{job: "real-api-record", run: "make real-api-check-test", want: 1},
		{job: "real-api-record", run: "make script-credentials-test", want: 1},
		{job: "real-api-hardware", run: "make real-api-check-hardware-test", want: 1},
	} {
		got := 0
		for _, step := range doc.Jobs[tc.job].Steps {
			if step.If != tc.ifCondition || step.ContinueOnError != "" || doc.Jobs[tc.job].ContinueOnError != "" {
				continue
			}
			matches, reason := ciRequiredRun(step.Run, step.Shell, tc.run)
			if reason != "" {
				t.Errorf("%s required step %q: %s", tc.job, tc.run, reason)
			}
			if matches {
				got++
			}
		}
		if got != tc.want {
			t.Errorf("%s has %d required steps matching run %q and if %q, want %d", tc.job, got, tc.run, tc.ifCondition, tc.want)
		}
	}
	cmd := exec.Command("make", "--no-print-directory", "-n", "test-unit", "TEST_PACKAGES=./internal/repocheck")
	cmd.Dir = repoRoot(t)
	dryRun, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("make -n test-unit: %v\n%s", err, dryRun)
	}
	for line := range strings.Lines(string(dryRun)) {
		if strings.HasPrefix(line, "go test ") && slices.Contains(strings.Fields(line), "-race") {
			return
		}
	}
	t.Errorf("make test-unit must run go test with -race, got %s", dryRun)
}

var (
	ciMasksFailure = regexp.MustCompile(`(?:^|[;&|()])[ \t]*(true|:|exit[ \t]+0|set[ \t]+(?:\+[a-z]*e[a-z]*|\+o[ \t]+errexit))(?:[ \t;&|()]|$)`)
	ciQuotedWord   = regexp.MustCompile(`"[^"\\]*(?:\\.[^"\\]*)*"|'[^']*'|\\.|[<>]&|>\||&>>?|(?:^|[ \t])#.*`)
	ciParamCheck   = regexp.MustCompile(`^:(?:[ \t]+"\$\{[a-zA-Z_][a-zA-Z0-9_]*:?\?[^"}]*\}")+[ \t]*(?:#.*)?$`)
	ciOperator     = regexp.MustCompile(`\|\||\|&|[|;&()]`)
	ciPipefail     = regexp.MustCompile(`^set[ \t]+-o[ \t]+pipefail(?:[ \t]*;)?$`)
	ciBraceBranch  = regexp.MustCompile(`^\{([^{}]*)[;\n][ \t\n]*\}[ \t]*(?:;[ \t]*)?(?:\n|$)`)
	ciExitStatus   = regexp.MustCompile(`^exit[ \t]+(-?[0-9]+)$`)
)

func ciRequiredRun(run, shell, command string) (bool, string) {
	raw := strings.Split(strings.ReplaceAll(run, "\\\n", ""), "\n")
	lines := make([]string, len(raw))
	for i, line := range raw {
		line = strings.TrimSpace(line)
		if ciParamCheck.MatchString(line) {
			lines[i] = "_"
			continue
		}
		// Only unquoted shell operators affect the gate's exit status.
		lines[i] = strings.TrimSpace(ciQuotedWord.ReplaceAllStringFunc(line, func(word string) string {
			if strings.HasPrefix(strings.TrimSpace(word), "#") {
				return ""
			}
			return "_"
		}))
	}
	pipefail := shell == "bash" || shell == "bash -o pipefail {0}"
	for i, line := range lines {
		if line != "" {
			first, rest, _ := strings.Cut(line, ";")
			if ciPipefail.MatchString(strings.TrimSpace(first)) {
				pipefail = true
				lines[i] = strings.TrimSpace(rest)
			}
			break
		}
	}
	want := strings.Fields(command)
	found := command == ""
	var masked string
	for i, line := range lines {
		head := line
		op := ciOperator.FindStringIndex(line)
		if op != nil {
			head = line[:op[0]]
		}
		if startsCICommand(strings.Fields(head), want) {
			found = true
			if op != nil {
				operator := line[op[0]:op[1]]
				if !pipefail && (operator == "|" || operator == "|&") {
					return false, "pipeline requires pipefail"
				}
				// Check a fallback on both a plain gate and a pipefail-enabled pipeline.
				chain, _, _ := strings.Cut(line[op[0]:], ";")
				if offset := strings.Index(chain, "||"); offset >= 0 {
					branch := line[op[0]+offset+2:] + "\n" + strings.Join(lines[i+1:], "\n")
					if !ciBranchExitsNonzero(branch) {
						return false, "|| fallback must end with a nonzero exit"
					}
				}
			}
		}
		if match := ciMasksFailure.FindStringSubmatch(line); match != nil && masked == "" {
			masked = strconv.Quote(match[1]) + " can mask a failure in " + strconv.Quote(strings.TrimSpace(raw[i]))
		}
	}
	if found && masked != "" {
		return false, masked
	}
	return found, ""
}

func ciBranchExitsNonzero(branch string) bool {
	branch = strings.TrimSpace(branch)
	last, _, _ := strings.Cut(branch, "\n")
	if group := ciBraceBranch.FindStringSubmatch(branch); group != nil {
		body := strings.TrimSpace(group[1])
		last = body[strings.LastIndexAny(body, ";\n")+1:]
	}
	match := ciExitStatus.FindStringSubmatch(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(last), ";")))
	if match == nil {
		return false
	}
	status, err := strconv.Atoi(match[1])
	return err == nil && status%256 != 0
}

func TestCIRequiredRunWrappers(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		run, shell, reason string
	}{
		{run: "make osv-check 2>&1|tee osv.log", reason: "pipeline requires pipefail"},
		{run: "make osv-check | tee osv.log", shell: "bash -o pipefail {0}"},
		{run: "set -o pipefail; make osv-check | tee osv.log"},
		{run: "set -o pipefail\nmake osv-check | tee osv.log || echo ignored", reason: "|| fallback"},
		{run: `make osv-check LABEL="a | b || c"`},
		{run: "make osv-check || {\n  echo 'See SECURITY.md'\n  exit 2\n}"},
		{run: "make osv-check || exit 256", reason: "|| fallback"},
		{run: ": \"${BASE_SHA:?set BASE_SHA}\"\nmake osv-check"},
		{run: "set +e\nmake osv-check", reason: "set +e"},
	} {
		got, reason := ciRequiredRun(tc.run, tc.shell, "make osv-check")
		if got != (tc.reason == "") || !strings.Contains(reason, tc.reason) {
			t.Errorf("run %q, shell %q: matches = %t, reason = %q, want reason containing %q", tc.run, tc.shell, got, reason, tc.reason)
		}
	}
}

func startsCICommand(words, want []string) bool {
	if len(want) == 0 {
		return false
	}
	for len(words) >= len(want) {
		if slices.Equal(words[:len(want)], want) {
			return true
		}
		if !strings.Contains(words[0], "=") {
			return false
		}
		words = words[1:]
	}
	return false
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
	if want := []string{"1.15.5", "1.16.7", "1.17.3"}; !slices.Equal(terraform, want) {
		t.Errorf("Terraform acceptance versions = %v, want %v", terraform, want)
	}
	tofu := slices.Clone(jobs["testacc-opentofu"].Strategy.Matrix.Tofu)
	slices.Sort(tofu)
	if want := []string{"1.12.13", "1.13.11"}; !slices.Equal(tofu, want) {
		t.Errorf("OpenTofu acceptance versions = %v, want %v", tofu, want)
	}
}
