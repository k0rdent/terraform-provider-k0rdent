package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/cliout"
)

type selection struct {
	Jobs    map[string]bool `json:"jobs"`
	Release bool            `json:"release"`
}

// These jobs cover the whole tree and run on every pull request.
const always = "tracked-ignored records public-text secrets test"

const acceptance = "testacc testacc-opentofu"
const releaseValidation = "release-validation"
const behavior = acceptance + " real-api-hardware against-fake formal plan-quality upgrade upgrade-tofu"

// A rule can add jobs to those selected by another rule for the same path.
// The release flag also enables both unsigned release builds.
type rule struct {
	name    string
	matches func(string) bool
	jobs    string
	release bool
}

var jobIDs = strings.Fields(always + " " + behavior + ` workflow-audit real-api-record build sonar-quality
lint vulncheck vulncheck-binary gosec-budget osv docs release-checkout ` + releaseValidation)

var shared = rule{name: "shared", matches: paths(".github/", ".changelog/", "ci/", "scripts/", "Makefile", "go.mod", "go.sum",
	"go.work", "go.work.sum", ".go-release-version", "internal/fakeserver/", "internal/apiaudit/",
	"internal/testwait/", "internal/repocheck/", "internal/tools/cipaths/", "internal/tools/repoaudit/",
	"internal/tools/fakeapi/", "internal/tools/fakedrift/")}

var rules = []rule{
	{name: "docs", matches: docsInput, jobs: "docs"},
	{name: "formal", matches: paths("formal/"), jobs: "formal"},
	{name: "walkthrough-examples", matches: paths("examples/walkthrough/"),
		jobs: acceptance + " against-fake plan-quality real-api-hardware"},
	{name: "data-source-examples", matches: paths("examples/data-sources/"), jobs: acceptance},
	{name: "walkthrough-docs", matches: paths("docs/walkthrough-api.md", "docs/walkthrough-hardware.md"),
		jobs: "against-fake"},
	{name: "live-examples", matches: paths("examples/live/"), jobs: "real-api-record"},
	{name: "signing-key", matches: paths("docs/signing-key.asc"), jobs: releaseValidation},
	{name: "upgrade-changelog", matches: paths("CHANGELOG.md"), jobs: "upgrade upgrade-tofu"},
	{name: "code", matches: goSource, jobs: acceptance + " build sonar-quality lint vulncheck vulncheck-binary gosec-budget"},
	{name: "provider", matches: providerInput,
		jobs: behavior + " real-api-record docs " + releaseValidation, release: true},
	{name: "sdk", matches: paths("internal/k0rdent/"),
		jobs: behavior + " build real-api-record docs " + releaseValidation, release: true},
	{name: "sdk-generator", matches: paths("internal/openapi/", "internal/tools/clientspec/", "internal/tools/clientlimits/"),
		jobs: "build"},
	{name: "behavior", matches: paths("internal/acceptance/", "internal/realapi/", "internal/walkthrough/", "internal/cliout/",
		"internal/testutil/"), jobs: behavior + " docs " + releaseValidation},
	{name: "record", matches: paths("internal/realapi/", "internal/tools/realapi/", "internal/tools/demo/", "internal/quiet/",
		"internal/cliout/", "internal/testutil/", "internal/walkthrough/"),
		jobs: "real-api-record"},
	{name: "attribute-proof", matches: paths("internal/tools/attributeproof/"), jobs: acceptance},
	{name: "docs-generator", matches: paths("internal/tools/docsections/"), jobs: "docs"},
	{name: "bench", matches: paths("internal/tools/bench/"), jobs: "lint"},
	{name: "provider-lines", matches: paths("internal/tools/providerlines/"), jobs: "lint"},
	{name: "scorecard", matches: paths("internal/tools/scorecard/"), jobs: "sonar-quality gosec-budget"},
	{name: "release", matches: paths(".goreleaser.yaml", ".syft.yaml", ".syft.yml", "terraform-registry-manifest.json"),
		jobs: releaseValidation, release: true},
	{name: "release-tools", matches: paths("internal/tools/release/"), jobs: releaseValidation, release: true},
	{name: "release-checks", matches: paths("internal/tools/doctor/", "internal/quiet/"), jobs: releaseValidation},
	{name: "lint-config", matches: paths(".golangci.yml"), jobs: "lint gosec-budget"},
	{name: "secrets-config", matches: paths(".gitleaks.toml"), jobs: "secrets"},
}

func paths(patterns ...string) func(string) bool {
	return func(name string) bool {
		for _, pattern := range patterns {
			if name == pattern || strings.HasSuffix(pattern, "/") && strings.HasPrefix(name, pattern) {
				return true
			}
		}
		return false
	}
}

func docsInput(name string) bool {
	if paths("docs/", "templates/", "examples/")(name) {
		return true
	}
	return strings.HasSuffix(name, ".md") && !paths("internal/", "formal/")(name)
}

func goSource(name string) bool { return strings.HasSuffix(name, ".go") }

func providerInput(name string) bool {
	return goSource(name) && !strings.Contains(name, "/") ||
		paths("internal/provider/", "internal/testmatrix/")(name)
}

func emptySelection() selection {
	jobs := make(map[string]bool, len(jobIDs))
	for _, job := range jobIDs {
		jobs[job] = false
	}
	return selection{Jobs: jobs}
}

func allJobs() selection {
	s := emptySelection()
	for _, job := range jobIDs {
		s.Jobs[job] = true
	}
	s.Release = true
	return s
}

func (s *selection) add(r rule) {
	for _, job := range strings.Fields(r.jobs) {
		s.Jobs[job] = true
	}
	s.Release = s.Release || r.release
}

func (s *selection) addPath(name string) bool {
	needsSpecificRule := strings.HasPrefix(name, "internal/") && !strings.HasPrefix(name, "internal/tools/")
	matched := false
	for _, r := range rules {
		if r.matches(name) {
			s.add(r)
			matched = matched || r.name != "code" || !needsSpecificRule
		}
	}
	return matched
}

func selectPaths(names []string) selection {
	s := emptySelection()
	s.add(rule{jobs: always})
	for _, name := range names {
		if shared.matches(name) || !s.addPath(name) {
			return allJobs()
		}
	}
	return s
}

func changedPaths(ctx context.Context, dir, base, head string) ([]string, error) {
	if base == "" || head == "" {
		return nil, errors.New("pull_request classification needs both BASE and HEAD")
	}
	// #nosec G204 -- Git receives the two revisions after --end-of-options and no path arguments.
	cmd := exec.CommandContext(ctx, "git", "diff", "--name-only", "--no-renames", "-z", "--end-of-options", base, head, "--")
	cmd.Dir = dir
	diff, err := cmd.Output()
	if err != nil {
		var status *exec.ExitError
		if errors.As(err, &status) {
			return nil, fmt.Errorf("git diff: %w: %s", err, bytes.TrimSpace(status.Stderr))
		}
		return nil, fmt.Errorf("git diff: %w", err)
	}
	parts := bytes.Split(diff, []byte{0})
	if len(parts) > 0 && len(parts[len(parts)-1]) == 0 {
		parts = parts[:len(parts)-1]
	}
	paths := make([]string, 0, len(parts))
	for _, part := range parts {
		if len(part) == 0 {
			return nil, errors.New("git diff returned an empty path")
		}
		paths = append(paths, string(part))
	}
	return paths, nil
}

type pathFlags []string

func (p *pathFlags) String() string { return strings.Join(*p, ",") }
func (p *pathFlags) Set(value string) error {
	if value == "" {
		return errors.New("-path cannot be empty")
	}
	*p = append(*p, value)
	return nil
}

func run(ctx context.Context, args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("cipaths", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	event := flags.String("event", "pull_request", "GitHub event name")
	base := flags.String("base", "", "pull request base revision")
	head := flags.String("head", "", "pull request head revision")
	dir := flags.String("repo", ".", "repository to diff")
	githubOutput := flags.String("github-output", "", "GitHub output file to append jobs and release to")
	var synthetic pathFlags
	flags.Var(&synthetic, "path", "classify this changed path without reading git; repeatable")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected arguments: %s", strings.Join(flags.Args(), " "))
	}

	var s selection
	if *event == "pull_request" {
		paths := []string(synthetic)
		if len(paths) == 0 {
			var err error
			paths, err = changedPaths(ctx, *dir, *base, *head)
			if err != nil {
				return err
			}
		}
		s = selectPaths(paths)
	} else {
		switch *event {
		case "push", "workflow_dispatch", "schedule", "merge_group":
			s = allJobs()
		default:
			return fmt.Errorf("unsupported event %q", *event)
		}
	}
	encoded, err := json.Marshal(s)
	if err != nil {
		return err
	}
	if *githubOutput != "" {
		if outputErr := writeGitHubOutput(*githubOutput, s); outputErr != nil {
			return outputErr
		}
	}
	_, err = fmt.Fprintln(stdout, string(encoded))
	return err
}

func writeGitHubOutput(name string, selected selection) error {
	jobs, err := json.Marshal(selected.Jobs)
	if err != nil {
		return err
	}
	file, err := cliout.OpenAppend(name, "GitHub output", syscall.O_NOFOLLOW)
	if err != nil {
		return err
	}
	_, writeErr := fmt.Fprintf(file, "jobs=%s\nrelease=%t\n", jobs, selected.Release)
	return errors.Join(writeErr, file.Close())
}

func main() {
	if err := run(context.Background(), os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "cipaths:", err)
		os.Exit(1)
	}
}
