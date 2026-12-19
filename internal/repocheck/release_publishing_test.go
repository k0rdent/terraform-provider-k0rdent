package repocheck

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

var (
	topLevelReadOnly = regexp.MustCompile(`(?m)^permissions:\n  contents: read\n`)
	releaseDraft     = regexp.MustCompile(`(?m)^  draft: true$`)
	writePermission  = regexp.MustCompile(`(?m)^\s*(permissions:\s*write-all|[a-z-]+:\s*write)\s*$`)
	// The same grant written inline, `permissions: {contents: write}`, which
	// the line-by-line pattern above can't see.
	inlineWritePermission = regexp.MustCompile(`permissions:\s*\{[^}]*:\s*write\b`)

	releasePrerelease = regexp.MustCompile(`(?m)^  prerelease:[ \t]*(\S*)`)
)

// validateReleasePublishing keeps the GitHub Release, which the registries
// download from, behind the same checks as the signing. The signing job
// creates or refreshes a draft and publishes it only after validating the
// artifacts and checking the draft holds them. That job is the only one in
// any workflow that can write contents. Two nightly jobs write issues only,
// CodeQL's analyze job writes security events, and the Scorecard publisher
// gets an OIDC token to submit results.
func validateReleasePublishing(workflows map[string]string, goreleaser string) error {
	if err := validateDraftRelease(goreleaser); err != nil {
		return err
	}
	if _, ok := workflows["scorecard.yml"]; !ok {
		return fmt.Errorf("scorecard.yml is missing")
	}
	for name, workflow := range workflows {
		if err := validatePublishingPermissions(name, workflow); err != nil {
			return err
		}
	}
	return validateDraftPublishJob(workflows[releaseWorkflow])
}

const (
	releaseWorkflow   = "release-dispatch.yml"
	releaseSigningJob = "build-signed-artifacts"
)

func validateDraftRelease(goreleaser string) error {
	release, ok := yamlBlock(goreleaser, "release")
	if !ok {
		return fmt.Errorf(".goreleaser.yaml has no release section, so no GitHub Release for the registries")
	}
	if strings.Contains(release, "disable: true") {
		return fmt.Errorf(".goreleaser.yaml disables the GitHub release")
	}
	if !releaseDraft.MatchString(release) {
		return fmt.Errorf(".goreleaser.yaml publishes the release before release-dispatch.yml validates it. Set draft: true")
	}
	if !strings.Contains(release, "terraform-registry-manifest.json") {
		return fmt.Errorf(".goreleaser.yaml leaves the registry manifest off the release")
	}
	// registry.terraform.io ignores a GitHub release marked pre-release, so a
	// candidate marked one never reaches it.
	if m := releasePrerelease.FindStringSubmatch(release); m != nil && m[1] != "false" {
		return fmt.Errorf(".goreleaser.yaml sets prerelease: %s, and registry.terraform.io ignores a release marked pre-release", m[1])
	}

	return nil
}

func validatePublishingPermissions(name, workflow string) error {
	if name == "scorecard.yml" {
		return validateScorecardPublisher(workflow)
	}
	if !topLevelReadOnly.MatchString(workflow) {
		return fmt.Errorf("%s doesn't start from permissions: contents: read", name)
	}
	outside := workflow
	switch name {
	case releaseWorkflow:
		if job, found := workflowJobBlock(workflow, releaseSigningJob); found {
			outside = strings.Replace(workflow, job, "", 1)
		}
	case "nightly.yml":
		outside = withoutNightlyIssueJobs(workflow)
	case "codeql.yml":
		outside = withoutCodeQLAnalyzeJob(workflow)
	}
	if m := writePermission.FindString(outside); m != "" {
		return fmt.Errorf("%s grants %q outside the %s job", name, strings.TrimSpace(m), releaseSigningJob)
	}
	if m := inlineWritePermission.FindString(workflow); m != "" {
		return fmt.Errorf("%s grants write inline as %q, which this check can't scope to a job; write it as a block", name, m)
	}
	if strings.Contains(workflow, "pull_request_target") {
		return fmt.Errorf("%s runs on pull_request_target, which hands a fork's code this repository's token", name)
	}
	return nil
}

func validateScorecardPublisher(workflow string) error {
	// The publishing API restricts workflow and job settings. Reject extra
	// keys so a shell step or job environment cannot slip through this test.
	var doc struct {
		Name        string `yaml:"name"`
		Concurrency struct {
			Group            string `yaml:"group"`
			CancelInProgress bool   `yaml:"cancel-in-progress"`
		} `yaml:"concurrency"`
		On struct {
			Push struct {
				Branches []string `yaml:"branches"`
			} `yaml:"push"`
			Schedule []struct {
				Cron string `yaml:"cron"`
			} `yaml:"schedule"`
			BranchProtectionRule yaml.Node `yaml:"branch_protection_rule"`
		} `yaml:"on"`
		Permissions map[string]string `yaml:"permissions"`
		Jobs        map[string]struct {
			Name        string            `yaml:"name"`
			RunsOn      string            `yaml:"runs-on"`
			Permissions map[string]string `yaml:"permissions"`
			Steps       []struct {
				Uses string            `yaml:"uses"`
				With map[string]string `yaml:"with"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	decoder := yaml.NewDecoder(strings.NewReader(workflow))
	decoder.KnownFields(true)
	if err := decoder.Decode(&doc); err != nil {
		return fmt.Errorf("scorecard.yml: %v", err)
	}
	weekly := regexp.MustCompile(`^\d{1,2} \d{1,2} \* \* [0-6]$`)
	if !slices.Equal(doc.On.Push.Branches, []string{"main"}) || doc.On.BranchProtectionRule.Kind == 0 ||
		len(doc.On.Schedule) != 1 || !weekly.MatchString(doc.On.Schedule[0].Cron) {
		return fmt.Errorf("Scorecard must run on pushes to main, branch protection changes and a weekly schedule")
	}
	if doc.Permissions == nil || len(doc.Permissions) != 0 {
		return fmt.Errorf("Scorecard must start with no workflow permissions")
	}
	job := doc.Jobs["publish"]
	permissions := map[string]string{"actions": "read", "contents": "read", "id-token": "write"}
	if len(doc.Jobs) != 1 || job.RunsOn != "ubuntu-latest" || !maps.Equal(job.Permissions, permissions) {
		return fmt.Errorf("Scorecard must use one Ubuntu job with actions read, contents read and id-token write")
	}
	if len(job.Steps) != 2 {
		return fmt.Errorf("Scorecard must use two steps (checkout and Scorecard action), got %d", len(job.Steps))
	}
	checkout, scorecard := job.Steps[0], job.Steps[1]
	if !strings.HasPrefix(checkout.Uses, "actions/checkout@") || checkout.With["persist-credentials"] != "false" {
		return fmt.Errorf("Scorecard must check out without persisting credentials")
	}
	if !strings.HasPrefix(scorecard.Uses, "ossf/scorecard-action@") || scorecard.With["publish_results"] != "true" ||
		scorecard.With["fail_on_publish_error"] != "true" {
		return fmt.Errorf("Scorecard must publish results and fail the step if the API rejects them")
	}
	return nil
}

func withoutNightlyIssueJobs(workflow string) string {
	outside := workflow
	// Each writes issues and nothing else, so it can't touch a release.
	for _, name := range []string{"report", "signing-key-reminder"} {
		job, found := workflowJobBlock(workflow, name)
		if !found {
			continue
		}
		grants := writePermission.FindAllString(job, -1)
		if len(grants) == 1 && strings.TrimSpace(grants[0]) == "issues: write" {
			outside = strings.Replace(outside, job, "", 1)
		}
	}
	return outside
}

func withoutCodeQLAnalyzeJob(workflow string) string {
	job, found := workflowJobBlock(workflow, "analyze")
	if !found {
		return workflow
	}
	grants := writePermission.FindAllString(job, -1)
	if len(grants) == 1 && strings.TrimSpace(grants[0]) == "security-events: write" &&
		strings.Contains(job, "\n    if: ${{ !github.event.repository.private }}\n") {
		return strings.Replace(workflow, job, "", 1)
	}
	return workflow
}

func validateDraftPublishJob(workflow string) error {
	job, ok := workflowJobBlock(workflow, releaseSigningJob)
	if !ok {
		return fmt.Errorf("%s has no %s job", releaseWorkflow, releaseSigningJob)
	}
	validate := strings.Index(job, "- name: Validate signed release artifacts")
	check := strings.Index(job, "- name: Check the draft holds the validated files")
	publish := strings.Index(job, "-F draft=false")
	switch {
	case publish == -1:
		return fmt.Errorf("%s never publishes the draft release", releaseSigningJob)
	case validate == -1 || validate > publish:
		return fmt.Errorf("%s publishes the release before validating the artifacts", releaseSigningJob)
	case check == -1 || check > publish:
		return fmt.Errorf("%s publishes the release without checking the draft holds the validated files", releaseSigningJob)
	}
	if !strings.Contains(job, "sha256sum --check --strict") {
		return fmt.Errorf("%s doesn't compare the draft's files with dist/", releaseSigningJob)
	}
	// The tag's .goreleaser.yaml can predate the fix, as a release branch's
	// does, so the publish clears the flag itself.
	publishLine := job[publish:]
	if end := strings.IndexByte(publishLine, '\n'); end != -1 {
		publishLine = publishLine[:end]
	}
	if !strings.Contains(publishLine, "-F prerelease=false") {
		return fmt.Errorf("%s publishes without -F prerelease=false, so a draft marked pre-release stays one and registry.terraform.io ignores it", releaseSigningJob)
	}
	return nil
}

// yamlBlock returns a top-level key's block: its line and every indented
// line after it.
func yamlBlock(doc, key string) (string, bool) {
	lines := strings.Split(doc, "\n")
	for i, line := range lines {
		if line != key+":" {
			continue
		}
		end := i + 1
		for end < len(lines) && (lines[end] == "" || strings.HasPrefix(lines[end], " ") || strings.HasPrefix(lines[end], "#")) {
			end++
		}
		return strings.Join(lines[i:end], "\n"), true
	}
	return "", false
}

func releasePublishingInputs(t *testing.T) (map[string]string, string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), ".goreleaser.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	return releaseSigningTestWorkflows(t), string(raw)
}

func TestDraftReleaseRequiresSBOMAssets(t *testing.T) {
	workflow, err := os.ReadFile(filepath.Join(repoRoot(t), ".github/workflows/release-dispatch.yml"))
	if err != nil {
		t.Fatal(err)
	}
	_, afterStep, found := strings.Cut(string(workflow), "- name: Check the draft holds the validated files")
	if !found {
		t.Fatal("release workflow has no draft check")
	}
	_, afterRun, found := strings.Cut(afterStep, "        run: |\n")
	if !found {
		t.Fatal("draft check has no run block")
	}
	var script strings.Builder
	for _, line := range strings.Split(afterRun, "\n") {
		if line != "" && !strings.HasPrefix(line, "          ") {
			break
		}
		script.WriteString(strings.TrimPrefix(line, "          "))
		script.WriteByte('\n')
	}

	const base = "terraform-provider-k0rdent_0.2.0"
	var archives []string
	for _, platform := range []string{"darwin_amd64", "darwin_arm64", "linux_amd64", "linux_arm64", "windows_amd64"} {
		archives = append(archives, base+"_"+platform+".zip")
	}
	all := append([]string{}, archives...)
	for _, archive := range archives {
		all = append(all, archive+".sbom.json", archive+".sbom.json.sig")
	}
	all = append(all, base+"_manifest.json", base+"_SHA256SUMS", base+"_SHA256SUMS.sig")
	if len(all) != 18 {
		t.Fatalf("fixture has %d files, want 18", len(all))
	}
	withoutSBOMs := append([]string{}, archives...)
	withoutSBOMs = append(withoutSBOMs, base+"_manifest.json", base+"_SHA256SUMS", base+"_SHA256SUMS.sig")

	run := func(t *testing.T, draftNames []string) (string, error) {
		t.Helper()
		directory := t.TempDir()
		runner := filepath.Join(directory, "runner")
		dist := filepath.Join(runner, "approved", "dist")
		for _, path := range []string{dist, runner, filepath.Join(directory, "bin")} {
			if err := os.MkdirAll(path, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		digests := make(map[string]string)
		for _, name := range all {
			content := []byte(name + "\n")
			if err := os.WriteFile(filepath.Join(dist, name), content, 0o600); err != nil {
				t.Fatal(err)
			}
			digests[name] = fmt.Sprintf("%x", sha256.Sum256(content))
		}
		type asset struct {
			Name   string `json:"name"`
			Digest string `json:"digest"`
		}
		draft := struct {
			ID     int     `json:"id"`
			Assets []asset `json:"assets"`
		}{ID: 123}
		for _, name := range draftNames {
			draft.Assets = append(draft.Assets, asset{Name: name, Digest: "sha256:" + digests[name]})
		}
		rawDraft, err := json.Marshal(draft)
		if err != nil {
			t.Fatal(err)
		}
		draftPath := filepath.Join(directory, "draft-response.json")
		if draftErr := os.WriteFile(draftPath, rawDraft, 0o600); draftErr != nil {
			t.Fatal(err)
		}
		gh := filepath.Join(directory, "bin", "gh")
		if ghErr := os.WriteFile(gh, []byte("#!/bin/sh\ncat \"$DRAFT_JSON\"\n"), 0o700); ghErr != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("bash", "-c", script.String())
		cmd.Dir = directory
		cmd.Env = append(os.Environ(),
			"PATH="+filepath.Join(directory, "bin")+":"+os.Getenv("PATH"),
			"DRAFT_JSON="+draftPath,
			"GITHUB_OUTPUT="+filepath.Join(directory, "github-output"),
			"GITHUB_REPOSITORY=example/provider",
			"RELEASE_TAG=v0.2.0",
			"RUNNER_TEMP="+runner,
		)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	t.Run("missing SBOMs", func(t *testing.T) {
		out, err := run(t, withoutSBOMs)
		if err == nil || !strings.Contains(out, ".sbom.json") {
			t.Fatalf("draft without SBOMs returned %v, want a missing SBOM error:\n%s", err, out)
		}
	})
	t.Run("complete", func(t *testing.T) {
		out, err := run(t, all)
		if err != nil {
			t.Fatalf("complete draft failed: %v\n%s", err, out)
		}
	})
}

func TestGoReleaserChecksumCommentMatchesArtifacts(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), ".goreleaser.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	text := strings.Join(strings.Fields(strings.ReplaceAll(string(raw), "#", "")), " ")
	if strings.Contains(text, "five archives and nothing else") {
		t.Error("checksum comment excludes the SBOMs and registry manifest")
	}
	for _, want := range []string{"detached signatures", "five release archives, their five SBOMs and the registry manifest"} {
		if !strings.Contains(text, want) {
			t.Errorf("checksum comment is missing %q", want)
		}
	}
}

// The one release guard that isn't a workflow: the README's dev_overrides
// selector names the provider by its registry address.
func TestReadmeDevOverridesSelectorIsCanonical(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `    "registry.terraform.io/k0rdent/k0rdent" =`) {
		t.Fatal("README dev_overrides selector is not canonical")
	}
}

func TestReleasePublishingAcceptsCurrentConfig(t *testing.T) {
	workflows, goreleaser := releasePublishingInputs(t)
	if err := validateReleasePublishing(workflows, goreleaser); err != nil {
		t.Fatal(err)
	}
}

func TestReleasePublishingRejectsRegressions(t *testing.T) {
	replace := func(file, old, repl string) func(map[string]string, *string) {
		return func(w map[string]string, g *string) {
			if file == ".goreleaser.yaml" {
				// Within the release section, since the checksum section
				// names the manifest the same way.
				head, tail, _ := strings.Cut(*g, "\nrelease:\n")
				*g = head + "\nrelease:\n" + strings.Replace(tail, old, repl, 1)
				return
			}
			w[file] = strings.Replace(w[file], old, repl, 1)
		}
	}
	tests := []struct {
		name   string
		mutate func(map[string]string, *string)
		want   string
	}{
		{"release turned off", replace(".goreleaser.yaml", "draft: true", "disable: true"), "disables the GitHub release"},
		{"published straight away", replace(".goreleaser.yaml", "draft: true", "draft: false"), "Set draft: true"},
		{"manifest left off", replace(".goreleaser.yaml", "  extra_files:\n    - glob: terraform-registry-manifest.json", "  extra_files:\n    - glob: other.json"), "leaves the registry manifest off"},
		{"write token for every job", replace("ci.yml", "permissions:\n  contents: read\n", "permissions:\n  contents: write\n"), "doesn't start from permissions: contents: read"},
		{"write token on another job", replace("ci.yml", "  build:\n", "  build:\n    permissions:\n      contents: write\n"), `grants "contents: write" outside`},
		{"issues token on another job", replace("ci.yml", "  build:\n", "  build:\n    permissions:\n      issues: write\n"), `grants "issues: write" outside`},
		{"inline write token on another job", replace("ci.yml", "  build:\n", "  build:\n    permissions: {contents: write}\n"), "grants write inline"},
		{"contents token on the nightly report", replace("nightly.yml", "    permissions:\n      actions: read\n      issues: write\n", "    permissions:\n      actions: read\n      issues: write\n      contents: write\n"), `grants "issues: write" outside`},
		{"contents token on the rotation reminder", replace("nightly.yml", "    permissions:\n      issues: write\n    steps:\n      - uses: actions/checkout", "    permissions:\n      issues: write\n      contents: write\n    steps:\n      - uses: actions/checkout"), `grants "issues: write" outside`},
		{"pull-requests token on the rotation reminder", replace("nightly.yml", "    permissions:\n      issues: write\n    steps:\n      - uses: actions/checkout", "    permissions:\n      issues: write\n      pull-requests: write\n    steps:\n      - uses: actions/checkout"), `grants "issues: write" outside`},
		{"issues token on the signing key check", replace("nightly.yml", "  signing-key:\n", "  signing-key:\n    permissions:\n      issues: write\n"), `grants "issues: write" outside`},
		{"issues token on a renamed reminder", replace("nightly.yml", "  signing-key-reminder:\n", "  signing-key-reminders:\n"), `grants "issues: write" outside`},
		{"contents token on CodeQL analysis", replace("codeql.yml", "      security-events: write\n", "      security-events: write\n      contents: write\n"), `grants "security-events: write" outside`},
		{"write token on another CodeQL job", replace("codeql.yml", "  analyze:\n", "  other:\n    permissions:\n      contents: write\n  analyze:\n"), `grants "contents: write" outside`},
		{"renamed CodeQL analysis job", replace("codeql.yml", "  analyze:\n", "  analysis:\n"), `grants "security-events: write" outside`},
		{"CodeQL analysis on a private repository", replace("codeql.yml", "    if: ${{ !github.event.repository.private }}\n", ""), `grants "security-events: write" outside`},
		{"Scorecard workflow missing", func(w map[string]string, _ *string) { delete(w, "scorecard.yml") }, "scorecard.yml is missing"},
		{"Scorecard workflow-level write permission", replace("scorecard.yml", "permissions: {}", "permissions: {id-token: write}"), "no workflow permissions"},
		{"Scorecard job gets another write permission", replace("scorecard.yml", "      contents: read", "      contents: write"), "with actions read, contents read and id-token write"},
		{"Scorecard gets a shell step", replace("scorecard.yml", "    steps:\n", "    steps:\n      - run: echo Scorecard\n"), "field run not found"},
		{"Scorecard results stay local", replace("scorecard.yml", "publish_results: true", "publish_results: false"), "must publish results"},
		{"pull_request_target", replace("changelog.yml", "  pull_request:\n", "  pull_request_target:\n"), "pull_request_target"},
		{"never published", replace("release-dispatch.yml", "-F draft=false", "-F draft=true"), "never publishes"},
		{"published before validation", replace("release-dispatch.yml", "- name: Validate signed release artifacts", "- name: Validate later"), "before validating"},
		{"published without the draft check", replace("release-dispatch.yml", "- name: Check the draft holds the validated files", "- name: Look at the draft"), "without checking the draft"},
		{"draft not compared", replace("release-dispatch.yml", "sha256sum --check --strict", "true"), "doesn't compare the draft's files"},
		{"candidates marked pre-release", replace(".goreleaser.yaml", "  draft: true\n", "  draft: true\n  prerelease: auto\n"), "registry.terraform.io ignores a release marked pre-release"},
		{"every release marked pre-release", replace(".goreleaser.yaml", "  draft: true\n", "  draft: true\n  prerelease: true\n"), "registry.terraform.io ignores a release marked pre-release"},
		{"pre-release flag kept at publish", replace("release-dispatch.yml", " -F prerelease=false", ""), "publishes without -F prerelease=false"},
		{"pre-release flag set at publish", replace("release-dispatch.yml", "-F prerelease=false", "-F prerelease=true"), "publishes without -F prerelease=false"},
		{"pre-release flag cleared outside the publish", func(w map[string]string, g *string) {
			replace("release-dispatch.yml", " -F prerelease=false", "")(w, g)
			replace("release-dispatch.yml", "latest=false\n", "latest=false\n          echo -F prerelease=false\n")(w, g)
		}, "publishes without -F prerelease=false"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			workflows, goreleaser := releasePublishingInputs(t)
			before := fmt.Sprint(workflows) + goreleaser
			tt.mutate(workflows, &goreleaser)
			if fmt.Sprint(workflows)+goreleaser == before {
				t.Fatal("the mutation matched nothing, so it tests nothing")
			}
			err := validateReleasePublishing(workflows, goreleaser)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("validateReleasePublishing() error = %v, want %q", err, tt.want)
			}
		})
	}
}
