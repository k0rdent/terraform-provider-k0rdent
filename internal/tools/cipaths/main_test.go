package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

func selectedJobs(s selection) []string {
	var out []string
	for _, job := range jobIDs {
		if s.Jobs[job] {
			out = append(out, job)
		}
	}
	return out
}

const wholeTreeJobs = "tracked-ignored records public-text secrets test fixture-quality"
const goJobs = "testacc testacc-opentofu build sonar-quality lint vulncheck vulncheck-binary gosec-budget code-size"
const lifecycleJobs = "real-api-hardware against-fake formal plan-quality upgrade upgrade-tofu"
const productJobs = goJobs + " " + lifecycleJobs + " real-api-record docs release-validation"
const everyJob = wholeTreeJobs + " " + productJobs + " workflow-audit osv release-checkout"

func requireExactJobs(t *testing.T, s selection, want string) {
	t.Helper()
	got := selectedJobs(s)
	expected := strings.Fields(want)
	slices.Sort(got)
	slices.Sort(expected)
	if !slices.Equal(got, expected) {
		t.Fatalf("selected = %v, want %v", got, expected)
	}
}

func TestPathGroups(t *testing.T) {
	type fixture struct {
		group    string
		paths    []string
		selected string
		release  bool
	}
	tests := []fixture{
		{group: "shared", paths: []string{
			".github/workflows/ci.yml", ".github/dependabot.yml", ".github/README.md",
			"ci/sonar-issues.tsv", "ci/README.md", "scripts/check.sh", "scripts/README.md",
			"Makefile", "go.mod", "go.sum", "go.work", "go.work.sum", ".go-release-version",
			"internal/fakeserver/server.go", "internal/tools/fakeapi/main.go", "internal/tools/fakedrift/main.go",
			"internal/apiaudit/audit.go", "internal/testwait/wait.go", "internal/repocheck/repo_test.go",
			"internal/tools/repoaudit/main.go", "internal/tools/cipaths/main.go",
		}, selected: everyJob, release: true},
		{group: "docs", paths: []string{
			"README.md", "TESTING.md", "docs/guides/import.md", "docs/resources/kubernetes_cluster.md",
			"templates/guides/import.md.tmpl", "examples/resources/project/resource.tf", "examples/demo/main.tf",
		}, selected: wholeTreeJobs + " docs"},
		{group: "formal", paths: []string{"formal/ClusterCreate.tla", "formal/README.md"}, selected: wholeTreeJobs + " formal"},
		{group: "formal-go", paths: []string{"formal/drift/main.go", "formal/drift/main_test.go"}, selected: wholeTreeJobs + " " + goJobs + " formal"},
		{group: "walkthrough-examples", paths: []string{"examples/walkthrough/full/main.tf", "examples/walkthrough/setup.sh"},
			selected: wholeTreeJobs + " docs testacc testacc-opentofu against-fake plan-quality real-api-hardware"},
		{group: "data-source-examples", paths: []string{"examples/data-sources/k0rdent_vpc/data-source.tf", "examples/data-sources/k0rdent_security_group/data-source.tf"},
			selected: wholeTreeJobs + " docs testacc testacc-opentofu"},
		{group: "walkthrough-docs", paths: []string{"docs/walkthrough-api.md", "docs/walkthrough-hardware.md"},
			selected: wholeTreeJobs + " docs against-fake"},
		{group: "live-examples", paths: []string{"examples/live/storage/main.tf"}, selected: wholeTreeJobs + " docs real-api-record"},
		{group: "signing-key", paths: []string{"docs/signing-key.asc"}, selected: wholeTreeJobs + " docs release-validation"},
		{group: "upgrade-changelog", paths: []string{"CHANGELOG.md"}, selected: wholeTreeJobs + " docs upgrade upgrade-tofu"},
		{group: "code", paths: []string{"internal/tools/commentratchet/main.go", "internal/tools/newtool/x.go"}, selected: wholeTreeJobs + " " + goJobs},
		{group: "provider", paths: []string{"main.go", "main_test.go", "version.go", "internal/provider/cluster.go", "internal/testmatrix/record.go"},
			selected: wholeTreeJobs + " " + productJobs, release: true},
		{group: "sdk", paths: []string{"internal/k0rdent/sdk/client.go", "internal/k0rdent/fake/main.go"}, selected: wholeTreeJobs + " " + productJobs, release: true},
		{group: "sdk-non-go", paths: []string{"internal/k0rdent/README.md", "internal/k0rdent/spec/openapi.yaml"},
			selected: wholeTreeJobs + " " + lifecycleJobs + " testacc testacc-opentofu build real-api-record docs release-validation", release: true},
		{group: "sdk-generator", paths: []string{"internal/openapi/k0rdent.yaml"}, selected: wholeTreeJobs + " build"},
		{group: "behavior", paths: []string{"internal/acceptance/import_test.go"},
			selected: wholeTreeJobs + " " + goJobs + " " + lifecycleJobs + " docs release-validation"},
		{group: "record", paths: []string{"internal/tools/demo/main.go"}, selected: wholeTreeJobs + " " + goJobs + " real-api-record"},
		{group: "record-dependencies", paths: []string{"internal/cliout/x.go", "internal/testutil/git.go", "internal/walkthrough/walkthrough.go"},
			selected: wholeTreeJobs + " " + productJobs},
		{group: "attribute-proof", paths: []string{"internal/tools/attributeproof/testdata/attributes.tsv"}, selected: wholeTreeJobs + " testacc testacc-opentofu"},
		{group: "docs-generator", paths: []string{"internal/tools/docsections/main.go"}, selected: wholeTreeJobs + " " + goJobs + " docs"},
		{group: "bench", paths: []string{"internal/tools/bench/budget.json"}, selected: wholeTreeJobs + " lint"},
		{group: "provider-lines", paths: []string{"internal/tools/providerlines/testdata/budget.tsv"}, selected: wholeTreeJobs + " lint"},
		{group: "lint-suppressions", paths: []string{"internal/tools/lintsuppressions/testdata/budget.tsv"}, selected: wholeTreeJobs + " gosec-budget"},
		{group: "release", paths: []string{".goreleaser.yaml"}, selected: wholeTreeJobs + " release-validation", release: true},
		{group: "release-tools", paths: []string{"internal/tools/release/artifacts.go"}, selected: wholeTreeJobs + " " + goJobs + " release-validation", release: true},
		{group: "release-checks", paths: []string{"internal/tools/doctor/main.go"}, selected: wholeTreeJobs + " " + goJobs + " release-validation"},
		{group: "lint-config", paths: []string{".golangci.yml"}, selected: wholeTreeJobs + " lint gosec-budget"},
		{group: "secrets-config", paths: []string{".gitleaks.toml"}, selected: wholeTreeJobs},
		{group: "unknown", paths: []string{"new-file.xyz", "internal/unknown/README.md", "internal/newpkg/x.go", "ci-neighbor/file.txt"},
			selected: everyJob, release: true},
	}
	for _, rule := range rules {
		if !slices.ContainsFunc(tests, func(tc fixture) bool { return tc.group == rule.name }) {
			t.Errorf("rule %q has no path fixture", rule.name)
		}
	}
	for _, tc := range tests {
		t.Run(tc.group, func(t *testing.T) {
			for _, path := range tc.paths {
				t.Run(path, func(t *testing.T) {
					got := selectPaths([]string{path})
					requireExactJobs(t, got, tc.selected)
					if got.Release != tc.release {
						t.Errorf("release rehearsal = %t, want %t", got.Release, tc.release)
					}
				})
			}
		})
	}
}

func TestDependencyPathsSelectRootJobs(t *testing.T) {
	repo, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(repo)
	if err != nil {
		t.Fatal(err)
	}
	var rootGoFiles []string
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".go") {
			rootGoFiles = append(rootGoFiles, entry.Name())
		}
	}
	if len(rootGoFiles) == 0 {
		t.Fatal("no Go files at the repository root")
	}
	for _, root := range []struct {
		pattern string
		jobs    string
		release bool
	}{
		{pattern: ".", jobs: productJobs, release: true},
		{pattern: "./internal/acceptance", jobs: "testacc testacc-opentofu against-fake plan-quality upgrade upgrade-tofu docs"},
		{pattern: "./internal/realapi", jobs: "real-api-hardware real-api-record"},
		{pattern: "./formal/...", jobs: "formal"},
		{pattern: "./internal/tools/release/...", jobs: "release-validation"},
		{pattern: "./internal/tools/doctor", jobs: "release-validation"},
		{pattern: "./internal/tools/docsections", jobs: "docs"},
		{pattern: "./internal/tools/demo", jobs: "real-api-record"},
		{pattern: "./internal/tools/realapi", jobs: "real-api-record"},
	} {
		t.Run(root.pattern, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), "go", "list", "-test", "-deps", "-f",
				`{{if .Module}}{{if .Module.Main}}{{.Dir}}{{end}}{{end}}`, root.pattern)
			cmd.Dir = repo
			out, err := cmd.Output()
			if err != nil {
				var exit *exec.ExitError
				if errors.As(err, &exit) {
					t.Fatalf("go list: %v\n%s", err, exit.Stderr)
				}
				t.Fatal(err)
			}
			dirs := strings.Split(strings.TrimSpace(string(out)), "\n")
			if dirs[0] == "" {
				t.Fatal("go list returned no packages in the main module")
			}
			slices.Sort(dirs)
			var probes []string
			for _, dir := range slices.Compact(dirs) {
				if dir == "" {
					continue
				}
				rel, err := filepath.Rel(repo, dir)
				if err != nil {
					t.Fatal(err)
				}
				if rel == "." {
					probes = append(probes, rootGoFiles...)
				} else {
					probes = append(probes, filepath.ToSlash(filepath.Join(rel, "x.go")))
				}
			}
			for _, path := range probes {
				// A full-run fallback would otherwise hide a missing package rule.
				explicit := emptySelection()
				if !shared.matches(path) && !explicit.addPath(path) {
					t.Errorf("%s has no explicit path coverage", path)
				}
				selected := selectPaths([]string{path})
				for _, job := range strings.Fields(root.jobs) {
					if !selected.Jobs[job] {
						t.Errorf("%s did not select %s", path, job)
					}
				}
				if root.release && !selected.Release {
					t.Errorf("%s did not select the release rehearsal", path)
				}
			}
		})
	}
}

func TestSelectionsCombineAcrossFiles(t *testing.T) {
	got := selectPaths([]string{"docs/README.md", "formal/model.tla", ".golangci.yml"})
	requireExactJobs(t, got, wholeTreeJobs+" docs formal lint gosec-budget")
}

func TestWorkflowOutputs(t *testing.T) {
	output := filepath.Join(t.TempDir(), "output")
	var stdout bytes.Buffer
	if err := run(t.Context(), []string{"-path", "docs/guide.md", "-github-output", output}, &stdout); err != nil {
		t.Fatal(err)
	}
	var got selection
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	requireExactJobs(t, got, wholeTreeJobs+" docs")
	jobs, err := json.Marshal(got.Jobs)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	if want := "jobs=" + string(jobs) + "\nrelease=false\n"; string(raw) != want {
		t.Errorf("GitHub output = %q, want %q", raw, want)
	}
}

func TestWorkflowOutputRejectsSymlinkOutsideItsDirectory(t *testing.T) {
	target := filepath.Join(t.TempDir(), "untouched")
	if err := os.WriteFile(target, []byte("original\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(t.TempDir(), "output")
	if err := os.Symlink(target, output); err != nil {
		t.Skipf("cannot create a symlink: %v", err)
	}
	if err := run(t.Context(), []string{"-path", "docs/guide.md", "-github-output", output}, &bytes.Buffer{}); err == nil {
		t.Error("expected a GitHub output error for a symlink outside its directory")
	}
	contents, err := os.ReadFile(target)
	if err != nil || string(contents) != "original\n" {
		t.Fatalf("symlink target = %q, %v", contents, err)
	}
}

func TestWorkflowOutputRefusesDanglingSymlinkWithoutCreatingTarget(t *testing.T) {
	dir := t.TempDir()
	const target = "untouched"
	output := filepath.Join(dir, "output")
	if err := os.Symlink(target, output); err != nil {
		t.Fatal(err)
	}
	if err := run(t.Context(), []string{"-path", "docs/guide.md", "-github-output", output}, &bytes.Buffer{}); err == nil {
		t.Error("expected a GitHub output error for a dangling symlink")
	}
	if _, err := os.Lstat(filepath.Join(dir, target)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("opening a symlink created its missing target: %v", err)
	}
}

func TestNonPullRequestEventsSelectEveryJob(t *testing.T) {
	for _, event := range []string{"push", "workflow_dispatch", "schedule", "merge_group"} {
		t.Run(event, func(t *testing.T) {
			var out bytes.Buffer
			if err := run(context.Background(), []string{"-event", event}, &out); err != nil {
				t.Fatal(err)
			}
			var got selection
			if err := json.Unmarshal(out.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, allJobs()) {
				t.Fatalf("selection = %v, want all jobs", got)
			}
		})
	}
}

func TestAggregateResultRules(t *testing.T) {
	steps := readWorkflow(t).Jobs["ci"].Steps
	if len(steps) != 1 || steps[0].Shell != "bash" || steps[0].Run == "" {
		t.Fatal("the CI job must have one Bash step for its verdict")
	}
	script := steps[0].Run
	base := `{"changes":{"result":"success"},"build":{"result":"success"},"docs":{"result":"skipped"}}`
	for _, tc := range []struct{ name, results, expected, want string }{
		{name: "selected success and intentional skip", results: base, expected: `{"build":true,"docs":false}`},
		{name: "selected skipped", results: base, expected: `{"build":true,"docs":true}`, want: "docs=skipped, required=true"},
		{name: "selected cancelled", results: `{"changes":{"result":"success"},"build":{"result":"cancelled"}}`, expected: `{"build":true}`, want: "build=cancelled, required=true"},
		{name: "selected failure", results: `{"changes":{"result":"success"},"build":{"result":"failure"}}`, expected: `{"build":true}`, want: "build=failure, required=true"},
		{name: "unselected failure", results: `{"changes":{"result":"success"},"build":{"result":"failure"}}`, expected: `{"build":false}`, want: "build=failure, required=false"},
		{name: "selector failure", results: `{"changes":{"result":"failure"},"build":{"result":"skipped"}}`, expected: `{"build":false}`, want: "changes=failure"},
		{name: "empty map", results: base, want: "changes did not emit a job map"},
		{name: "missing map entry", results: base, expected: `{"build":true}`, want: "job map mismatch"},
		{name: "extra map entry", results: `{"changes":{"result":"success"},"build":{"result":"success"}}`, expected: `{"build":true,"docs":false}`, want: "job map mismatch"},
		{name: "non-boolean map entry", results: base, expected: `{"build":true,"docs":"false"}`, want: "job map values must be booleans"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), "bash", "-c", script)
			cmd.Env = append(os.Environ(), "EXPECTED="+tc.expected, "JOB_RESULTS="+tc.results)
			out, err := cmd.CombinedOutput()
			if tc.want == "" {
				if err != nil {
					t.Fatalf("aggregate failed: %v: %s", err, out)
				}
				return
			}
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 1 || !strings.Contains(string(out), tc.want) {
				t.Fatalf("aggregate: %v: %s, want exit 1 and %q", err, out, tc.want)
			}
		})
	}
}

func TestChangedPathsNoRenamesDeletionAndMissingBase(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "work")
	if err := os.Mkdir(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	git(t, root, "init", "--bare", "-q", "--template=", "repo.git")
	t.Setenv("GIT_DIR", filepath.Join(root, "repo.git"))
	t.Setenv("GIT_WORK_TREE", dir)
	git(t, dir, "config", "user.email", "ci@example.com")
	git(t, dir, "config", "user.name", "CI Test")
	write := func(name, body string) {
		t.Helper()
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("internal/provider/old.go", "package provider\n")
	if err := os.Mkdir(filepath.Join(dir, "docs"), 0o750); err != nil {
		t.Fatal(err)
	}
	write("internal/provider/delete.go", "package provider\n")
	git(t, dir, "add", ".")
	git(t, dir, "commit", "--no-gpg-sign", "-qm", "base")
	base := strings.TrimSpace(git(t, dir, "rev-parse", "HEAD"))
	if err := os.Rename(filepath.Join(dir, "internal", "provider", "old.go"), filepath.Join(dir, "docs", "new.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "internal", "provider", "delete.go")); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "--no-gpg-sign", "-qm", "rename and delete")
	head := strings.TrimSpace(git(t, dir, "rev-parse", "HEAD"))
	paths, err := changedPaths(context.Background(), dir, base, head)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"internal/provider/old.go", "docs/new.md", "internal/provider/delete.go"} {
		if !slices.Contains(paths, want) {
			t.Errorf("diff paths %v do not contain %s", paths, want)
		}
	}
	s := selectPaths(paths)
	t.Logf("diff paths=%v; selected=%v; release rehearsal=%t", paths, selectedJobs(s), s.Release)
	requireExactJobs(t, s, wholeTreeJobs+" "+productJobs)
	if !s.Release {
		t.Error("a provider-to-docs rename did not select the release rehearsal")
	}
	if _, err := changedPaths(context.Background(), dir, "0000000000000000000000000000000000000000", head); err == nil || !strings.Contains(err.Error(), "git diff") {
		t.Fatalf("missing base error = %v", err)
	}
	if _, err := changedPaths(t.Context(), dir, "--ignore-all-space", head); err == nil {
		t.Fatal("accepted a diff option as the base revision")
	}
}

type workflow struct {
	Jobs map[string]struct {
		Steps []struct {
			Shell string `yaml:"shell"`
			Run   string `yaml:"run"`
		} `yaml:"steps"`
	} `yaml:"jobs"`
}

func readWorkflow(t *testing.T) workflow {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var doc workflow
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

func TestJobMapMatchesTheWorkflow(t *testing.T) {
	var workflowJobs []string
	for job := range readWorkflow(t).Jobs {
		if job != "changes" && job != "ci" {
			workflowJobs = append(workflowJobs, job)
		}
	}
	classifierJobs := slices.Clone(jobIDs)
	slices.Sort(classifierJobs)
	slices.Sort(workflowJobs)
	if !slices.Equal(classifierJobs, workflowJobs) {
		t.Fatalf("classifier jobs %v, workflow jobs %v", classifierJobs, workflowJobs)
	}
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, out)
	}
	return string(out)
}
