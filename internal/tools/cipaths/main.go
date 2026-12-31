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
	"strings"
	"syscall"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/cliout"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/gitread"
)

type selection struct {
	Jobs     map[string]bool        `json:"jobs"`
	Release  bool                   `json:"release"`
	Full     bool                   `json:"full"`
	Matrices map[string][]matrixLeg `json:"matrices"`
	excluded map[string][]matrixLeg
}

// These jobs cover the whole tree and run on every pull request.
const always = "tracked-ignored records public-text secrets fixture-quality"

const acceptance = "testacc testacc-opentofu testacc-records"
const againstFake = "against-fake"
const releaseValidation = "release-validation"
const scorecard = "openssf-scorecard"
const formalJob = "formal"
const release = "release"

const (
	hardwareSetDir  = "internal/hardwareset/"
	hardwareTurnDir = "internal/hardwareturn/"
	kindClientsDir  = "internal/kindclients/"
	poolCapacityDir = "internal/poolcapacity/"
)

// Recovery checks run for changes that can affect provider behavior.
const cbdRecovery = "cbd-recovery cbd-recovery-opentofu"
const behavior = acceptance + " " + cbdRecovery + " real-api-hardware " + againstFake + " formal plan-quality upgrade upgrade-tofu"

// A rule can add jobs to those selected by another rule for the same path.
// The release flag also enables both unsigned release builds.
type rule struct {
	name    string
	matches func(string) bool
	jobs    string
	release bool
}

var jobIDs = strings.Fields(always + " " + behavior + ` workflow-audit real-api-record build sonar-quality
lint vulncheck vulncheck-binary gosec-budget osv docs release-checkout test test-slow test-sdk code-size ` + releaseValidation + " " + scorecard)

var shared = rule{name: "shared", matches: paths(".github/", ".changelog/", "ci/", "scripts/", "Makefile", "go.mod", "go.sum",
	"go.work", "go.work.sum", ".go-release-version", "internal/fakeserver/", "internal/apiaudit/",
	"internal/testwait/", "internal/repocheck/", "internal/tools/cipaths/", "internal/tools/repoaudit/",
	"internal/tools/fakeapi/", "internal/tools/fakedrift/", "internal/gitread/", "internal/execpath/")}

var providerLinesPath = paths("internal/tools/providerlines/")

var rules = []rule{
	// The repository checks in the test job read every page.
	{name: "docs", matches: docsInput, jobs: "docs test"},
	{name: formalJob, matches: paths("formal/"), jobs: formalJob},
	{name: "walkthrough-examples", matches: paths("examples/walkthrough/"),
		jobs: acceptance + " " + againstFake + " plan-quality real-api-hardware"},
	{name: "gpu-cluster-example", matches: paths("examples/gpu-cluster-pipeline/",
		"docs/guides/gpu-cluster-pipeline.md", "templates/guides/gpu-cluster-pipeline.md.tmpl"), jobs: againstFake},
	{name: "data-source-examples", matches: paths("examples/data-sources/"), jobs: acceptance},
	{name: "published-network-examples", matches: paths(
		"examples/data-sources/k0rdent_security_group/", "examples/data-sources/k0rdent_subnets/", "examples/data-sources/k0rdent_networks/",
		"docs/data-sources/security_group.md", "docs/data-sources/subnets.md", "docs/data-sources/networks.md",
		"examples/resources/k0rdent_network/resource.tf", "docs/resources/network.md",
		"examples/resources/k0rdent_subnet/resource-single-host.tf", "docs/resources/subnet.md"), jobs: againstFake},
	{name: "published-infiniband-example", matches: paths("examples/resources/k0rdent_network/resource.tf",
		"docs/resources/network.md", "docs/guides/upgrade-to-1-0.md", "templates/guides/upgrade-to-1-0.md.tmpl"), jobs: "upgrade upgrade-tofu"},
	{name: "walkthrough-docs", matches: paths("docs/guides/walkthrough-api.md", "docs/guides/walkthrough-hardware.md"),
		jobs: againstFake},
	{name: "live-examples", matches: paths("examples/live/"), jobs: "real-api-record"},
	{name: "signing-key", matches: paths("docs/signing-key.asc"), jobs: releaseValidation},
	{name: "fake-api-operations", matches: paths("docs/design/fake-api-operations.md"), jobs: "test-sdk"},
	{name: "upgrade-changelog", matches: paths("CHANGELOG.md"), jobs: "upgrade upgrade-tofu"},
	{name: "code", matches: goSource, jobs: acceptance + " build sonar-quality lint vulncheck vulncheck-binary gosec-budget test code-size"},
	// The provider and demo suites read these as test inputs.
	{name: "slow-unit-inputs", matches: paths("examples/", ".golangci.yml", "CHANGELOG.md", "TESTING.md",
		"internal/tools/demo/", "docs/guides/known-limitations.md", "docs/guides/local-demo.md", "docs/design/fake-api-behavior.md",
		"docs/guides/release-notes.md", "docs/guides/upgrade-to-1-0.md", "docs/index.md", "docs/resources/", "docs/data-sources/", "docs/actions/",
		"templates/_partials/"), jobs: "test-slow"},
	{name: "provider", matches: providerInput,
		jobs: behavior + " real-api-record docs test-slow " + releaseValidation, release: true},
	{name: "sdk", matches: paths("internal/k0rdent/", "internal/tlsconfig/", "internal/hardwaremint/"),
		jobs: behavior + " build real-api-record docs test-slow test-sdk " + releaseValidation, release: true},
	{name: "sdk-generator", matches: paths("internal/openapi/", "internal/tools/clientspec/", "internal/tools/clientlimits/", "internal/tools/linediff/"),
		jobs: "build"},
	{name: "behavior", matches: paths("internal/acceptance/", "internal/realapi/", "internal/walkthrough/", "internal/cliout/",
		"internal/testutil/", kindClientsDir, "internal/kindtarget/", hardwareSetDir, hardwareTurnDir, poolCapacityDir, "internal/tools/releasenotes/"), jobs: behavior + " docs " + releaseValidation},
	{name: "record", matches: paths("internal/realapi/", "internal/tools/realapi/", "internal/tools/demo/", "internal/quiet/",
		"internal/cliout/", "internal/testutil/", "internal/walkthrough/", kindClientsDir, hardwareSetDir, hardwareTurnDir, poolCapacityDir, "internal/tools/releasenotes/"),
		jobs: "real-api-record"},
	{name: "attribute-proof", matches: paths("internal/tools/attributeproof/"), jobs: acceptance},
	{name: "docs-generator", matches: paths("internal/tools/docsections/", "internal/tools/schemadocs/"), jobs: "docs"},
	{name: "bench", matches: paths("internal/tools/bench/"), jobs: "lint"},
	{name: "provider-lines", matches: providerLinesPath, jobs: "lint"},
	{name: "lint-suppressions", matches: paths("internal/tools/lintsuppressions/"), jobs: "gosec-budget"},
	{name: release, matches: paths(".goreleaser.yaml", ".syft.yaml", ".syft.yml", "terraform-registry-manifest.json"),
		jobs: releaseValidation + " code-size", release: true},
	{name: "release-tools", matches: paths("internal/tools/release/", kindClientsDir, "internal/kindtarget/", hardwareSetDir, hardwareTurnDir, poolCapacityDir, "internal/publictext/"),
		jobs: releaseValidation, release: true},
	{name: "release-checks", matches: paths("internal/tools/doctor/", "internal/quiet/"), jobs: releaseValidation},
	{name: "lint-config", matches: paths(".golangci.yml"), jobs: "lint gosec-budget"},
	{name: "secrets-config", matches: paths(".gitleaks.toml"), jobs: "secrets"},
	{name: "openssf-scorecard", matches: paths("internal/tools/openssfscorecard/"), jobs: "test"},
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
	s.Full = true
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
		if shared.matches(name) && !docsInput(name) || !s.addPath(name) {
			s = allJobs()
			s.Full = false
			s.Jobs[scorecard] = false
			break
		}
	}
	return s
}

func changedPaths(ctx context.Context, dir, base, head string) ([]string, error) {
	if base == "" || head == "" {
		return nil, errors.New("pull_request classification needs both BASE and HEAD")
	}
	repo, err := gitread.Open(dir)
	if err != nil {
		return nil, fmt.Errorf("git diff: %w", err)
	}
	left, err := gitread.Commit(repo, base)
	if err != nil {
		return nil, fmt.Errorf("git diff: %w", err)
	}
	right, err := gitread.Commit(repo, head)
	if err != nil {
		return nil, fmt.Errorf("git diff: %w", err)
	}
	changes, err := gitread.Changes(ctx, left, right)
	if err != nil {
		return nil, fmt.Errorf("git diff: %w", err)
	}
	paths := make([]string, 0, len(changes))
	for _, change := range changes {
		paths = append(paths, change.Path)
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
	githubOutput := flags.String("github-output", "", "GitHub output file to append the selection to")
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
		case "push", "workflow_dispatch", "schedule", "merge_group", "workflow_call", release:
			s = allJobs()
		default:
			return fmt.Errorf("unsupported event %q", *event)
		}
	}
	if err := s.selectMatrices(*dir); err != nil {
		return err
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
	file, err := cliout.OpenAppend(name, "GitHub output", syscall.O_NOFOLLOW)
	if err != nil {
		return err
	}
	values := []struct {
		name  string
		value any
	}{
		{"jobs", selected.Jobs},
		{release, selected.Release},
		{"full", selected.Full},
		{"exclude", selected.excluded},
		{"matrices", selected.Matrices},
	}
	var data bytes.Buffer
	for _, output := range values {
		encoded, encodeErr := json.Marshal(output.value)
		if encodeErr != nil {
			return errors.Join(encodeErr, file.Close())
		}
		fmt.Fprintf(&data, "%s=%s\n", output.name, encoded)
	}
	_, writeErr := data.WriteTo(file)
	return errors.Join(writeErr, file.Close())
}

func main() {
	if err := run(context.Background(), os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "cipaths:", err)
		os.Exit(1)
	}
}
