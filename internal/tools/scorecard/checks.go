package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os/exec"
	"path"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

const (
	ciPath         = ".github/workflows/ci.yml"
	dependabot     = ".github/dependabot.yml"
	workflowPins   = "TestWorkflowActionsPassThisRepository"
	pipelineIndex  = "TestPipelineAcceptanceTestsAreIndexed"
	releaseConfig  = "TestReleasePublishingAcceptsCurrentConfig"
	releaseSign    = "TestProtectedReleaseSigningAcceptsCurrentWorkflows"
	goModEcosystem = "gomod"
)

type workflow struct {
	Jobs map[string]workflowJob `yaml:"jobs"`
}

type workflowJob struct {
	Name  string         `yaml:"name"`
	If    string         `yaml:"if"`
	Needs workflowNeeds  `yaml:"needs"`
	Steps []workflowStep `yaml:"steps"`
}

type workflowNeeds []string

func (n *workflowNeeds) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode && node.ShortTag() == "!!str" {
		*n = []string{node.Value}
		return nil
	}
	return node.Decode((*[]string)(n))
}

func (j workflowJob) runsWhenSelected(id string) bool {
	return j.If == "" || slices.Equal(j.Needs, []string{"changes"}) &&
		j.If == "needs.changes.result == 'success' && fromJSON(needs.changes.outputs.jobs)['"+id+"']"
}

type workflowStep struct {
	If              string `yaml:"if"`
	ContinueOnError string `yaml:"continue-on-error"`
	Run             string `yaml:"run"`
	Uses            string `yaml:"uses"`
	With            struct {
		Version string `yaml:"version"`
	} `yaml:"with"`
	Env map[string]string `yaml:"env"`
}

func (s workflowStep) required() bool {
	return s.If == "" && s.ContinueOnError == ""
}

func assess(tree fs.FS, paths []string, source sourceEvidence, tests repoTests) ([]result, error) {
	var ci workflow
	if err := readYAML(tree, ciPath, &ci); err != nil {
		return nil, err
	}
	dependencyFailures, err := dependabotFailures(tree)
	if err != nil {
		return nil, err
	}
	publicCount, invalidNames, err := publicTypeNames(tree, paths)
	if err != nil {
		return nil, err
	}
	quality := ci.goQualityFailures(tree, executeChecker)
	unitAndAcceptance := ci.missingCommands(
		"test", "make test-unit",
		"testacc", "make test-fake-lifecycle",
		"testacc-opentofu", "make test-fake-lifecycle TF_BIN=tofu",
	)
	unitAndAcceptance = append(unitAndAcceptance, raceTestFailures(executeChecker)...)
	nativeRules, gosecFailures := checkGosecBudget(source.gosec, gosecBudget)
	suppressionFailures := slices.Concat(source.nolint, gosecFailures,
		ci.missingCommands("gosec-budget", "make nolint-check", "gosec-budget", "make gosec-check"))
	return []result{
		{"Test strength / no direct sleeps in Go tests", 12, fmt.Sprintf("AST found %d direct time.Sleep calls.", len(source.sleeps)), source.sleeps},
		{"Test strength / Go packages have runnable tests", 12, fmt.Sprintf("%d of %d testable Go packages declare a runnable Test or Fuzz entry point.", source.packages-len(source.untested), source.packages), source.untested},
		{"Test strength / test skips give a reason", 6, fmt.Sprintf("%d of %d skip calls give a reason.", source.skipSites-len(source.skips), source.skipSites), source.skips},
		{"Test strength / unit and both acceptance jobs run", 10, "Checks that make test-unit enables the Go race detector and CI runs fake acceptance under Terraform and OpenTofu.",
			unitAndAcceptance},
		{"Gate integrity / all CI jobs count toward CI", 9, ciPath + " requires every job and checks each result for success.", ci.aggregateFailures()},
		{"Gate integrity / real API and pipeline checks", 8, "Checks the real API record and its negative control in CI, and runs the TESTING.md index test.",
			append(ci.missingCommands("real-api-record", "make real-api-record-check", "real-api-record", "make real-api-check-test"), tests.failures(pipelineIndex)...)},
		{"Gate integrity / lint reasons, native gosec and exception budget", 8,
			fmt.Sprintf("Checked %d Go lint directives and %d native gosec rule exceptions, and verified the native scan runs in CI.", source.suppressions, nativeRules),
			suppressionFailures},
		{"Supply chain / GitHub Actions pins and checkout credentials", 8, "Checks action pins, checkout credentials, lint beyond go vet and an enforced Go formatter.",
			slices.Concat(ci.missingCommands("release-validation", "make workflow-actions-test"), tests.failures(workflowPins), quality)},
		{"Supply chain / dependency updates and vulnerability scanning", 8, dependabot + " schedules the provider, Go scanner modules and GitHub Actions, with govulncheck and OSV-Scanner in CI.",
			append(ci.missingCommands("vulncheck", "make vulncheck", "osv", "make osv-check", "osv", "make osv-test"), dependencyFailures...)},
		{"Supply chain / secret and workflow scanners with negative controls", 5, ciPath + " runs gitleaks and zizmor with their negative-control targets.",
			ci.missingCommands("secrets", "make secrets-check", "secrets", "make secrets-test", "workflow-audit", "make zizmor", "workflow-audit", "make zizmor-test")},
		{"Supply chain / release evidence and signing", 4, "Runs repository tests for publishing settings, signed checksums, SBOMs and the protected signing workflow.",
			tests.failures(releaseConfig, releaseSign)},
		{"Naming / Terraform types use k0rdent snake case", 10, fmt.Sprintf("%d generated public type pages checked for matching k0rdent-prefixed headings and snake-case filenames.", publicCount), invalidNames},
	}, nil
}

func readYAML(tree fs.FS, name string, value any) error {
	raw, err := fs.ReadFile(tree, name)
	if err != nil {
		return err
	}
	if err := yaml.Unmarshal(raw, value); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

func (ci workflow) missingCommands(requirements ...string) []string {
	var failures []string
	for i := 0; i < len(requirements); i += 2 {
		job, command := requirements[i], requirements[i+1]
		if !ci.hasCommand(job, command) {
			failures = append(failures, fmt.Sprintf("CI job %s does not always run %q when selected", job, command))
		}
	}
	return failures
}

func (ci workflow) hasCommand(job, command string) bool {
	configured := ci.Jobs[job]
	if !configured.runsWhenSelected(job) {
		return false
	}
	for _, step := range configured.Steps {
		if step.required() && strings.TrimSpace(step.Run) == command {
			return true
		}
	}
	return false
}

func scriptHasCode(script string, fragments ...string) bool {
	for _, fragment := range fragments {
		found := false
		for _, line := range strings.Split(script, "\n") {
			line = strings.TrimSpace(line)
			if !strings.HasPrefix(line, "#") && strings.Contains(line, fragment) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func (ci workflow) aggregateFailures() []string {
	var failures []string
	aggregate := ci.Jobs["ci"]
	for job := range ci.Jobs {
		if job != "ci" && !slices.Contains(aggregate.Needs, job) {
			failures = append(failures, fmt.Sprintf("CI omits job %s from its required results", job))
		}
	}
	for _, step := range aggregate.Steps {
		if aggregate.Name == "CI" && aggregate.If == "always()" && step.required() &&
			step.Env["JOB_RESULTS"] == "${{ toJSON(needs) }}" && step.Env["EXPECTED"] == "${{ needs.changes.outputs.jobs }}" &&
			scriptHasCode(step.Run, `.value.result as $result`, `$expected[$job] as $required`,
				`$required and $result != "success"`, `if [[ -n "$not_ok" ]]`, "exit 1") {
			return failures
		}
	}
	return append(failures, "CI does not always fail when a required job fails or is skipped")
}

func dependabotFailures(tree fs.FS) ([]string, error) {
	var deps struct {
		Updates []struct {
			Ecosystem   string            `yaml:"package-ecosystem"`
			Directory   string            `yaml:"directory"`
			Directories []string          `yaml:"directories"`
			Schedule    map[string]string `yaml:"schedule"`
		} `yaml:"updates"`
	}
	if err := readYAML(tree, dependabot, &deps); err != nil {
		return nil, err
	}
	scheduled := make(map[string][]string)
	for _, update := range deps.Updates {
		if update.Schedule["interval"] != "" {
			scheduled[update.Ecosystem] = append(scheduled[update.Ecosystem], update.Directory)
			scheduled[update.Ecosystem] = append(scheduled[update.Ecosystem], update.Directories...)
		}
	}
	required := [][2]string{{goModEcosystem, "/"}, {goModEcosystem, "/ci/gosec"}, {goModEcosystem, "/ci/gitleaks"}, {goModEcosystem, "/ci/osv-scanner"}, {"github-actions", "/"}}
	var findings []string
	for _, scope := range required {
		if !slices.Contains(scheduled[scope[0]], scope[1]) {
			findings = append(findings, fmt.Sprintf("Dependabot has no scheduled %s updates for %s", scope[0], scope[1]))
		}
	}
	return findings, nil
}

type repoTests struct {
	passed map[string]bool
	output map[string]string
}

func runRepoTests(names []string) (repoTests, error) {
	filter := "^(" + strings.Join(names, "|") + ")$"
	cmd := exec.Command("go", "test", "-json", "-count=1", "-run", filter, "./internal/repocheck")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, runErr := cmd.Output()
	decoder := json.NewDecoder(bytes.NewReader(out))
	tests := repoTests{map[string]bool{}, map[string]string{}}
	for {
		var event struct{ Action, Test, Output string }
		if err := decoder.Decode(&event); err != nil {
			if err == io.EOF {
				break
			}
			return repoTests{}, fmt.Errorf("decode Go test output: %w", err)
		}
		if event.Action == "pass" && event.Test != "" {
			tests.passed[event.Test] = true
		}
		if event.Action == "output" && event.Test != "" {
			tests.output[event.Test] += event.Output
		}
	}
	if runErr != nil && len(tests.passed) == 0 && stderr.Len() > 0 {
		return repoTests{}, fmt.Errorf("run repository tests: %w\n%s", runErr, stderr.String())
	}
	return tests, nil
}

func (tests repoTests) failures(names ...string) []string {
	var failed []string
	for _, name := range names {
		if !tests.passed[name] {
			failed = append(failed, "go test ./internal/repocheck -run '^"+name+"$' did not pass")
		}
	}
	return failed
}

var terraformName = regexp.MustCompile(`^[a-z][a-z0-9]*(?:_[a-z0-9]+)*$`)

func publicTypeNames(tree fs.FS, paths []string) (int, []string, error) {
	count := 0
	var findings []string
	for _, name := range paths {
		switch path.Dir(name) {
		case "docs/actions", "docs/data-sources", "docs/ephemeral-resources", "docs/list-resources", "docs/resources":
		default:
			continue
		}
		count++
		stem := strings.TrimSuffix(path.Base(name), ".md")
		raw, err := fs.ReadFile(tree, name)
		if err != nil {
			return 0, nil, err
		}
		if !terraformName.MatchString(stem) || !strings.Contains(string(raw), "\n# k0rdent_"+stem+" (") {
			findings = append(findings, name+" needs a matching k0rdent_ heading and a snake-case filename")
		}
	}
	if count == 0 {
		findings = append(findings, "No generated Terraform type pages found")
	}
	return count, findings, nil
}
