package repocheck

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// nightlyReportScript is the run block of the nightly's report step, the
// script that opens, edits and closes the nightly-failing issue.
func nightlyReportScript(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), ".github", "workflows", "nightly.yml"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(raw), "\n")
	step := -1
	for i, line := range lines {
		if strings.TrimSpace(line) == "- name: open, update or close the nightly-failing issue" {
			step = i
			break
		}
	}
	if step < 0 {
		t.Fatal("nightly.yml has no step named open, update or close the nightly-failing issue")
	}
	var script []string
	indent := -1
	for _, line := range lines[step+1:] {
		trimmed := strings.TrimLeft(line, " ")
		depth := len(line) - len(trimmed)
		if indent < 0 {
			if trimmed == "run: |" {
				indent = depth
			}
			continue
		}
		if trimmed != "" && depth <= indent {
			break
		}
		script = append(script, strings.TrimPrefix(line, strings.Repeat(" ", indent+2)))
	}
	if len(script) == 0 {
		t.Fatal("the nightly-failing step has no run: | block")
	}
	return strings.Join(script, "\n") + "\n"
}

// The report step acts only on an issue the workflow opened. Anyone who can
// label an issue could otherwise have the nightly edit, comment on or close
// it.
func TestNightlyReportActsOnlyOnItsOwnIssue(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq isn't installed locally. The nightly runner and required CI job have it")
	}
	script := nightlyReportScript(t)
	const (
		// Oldest first, as the issues endpoint sorts them: someone else's
		// labeled issue, a pull request the workflow's user opened, and the
		// workflow's own issue.
		others = `{"number":7,"user":{"login":"someone"}}`
		pull   = `{"number":8,"user":{"login":"github-actions[bot]"},"pull_request":{"url":"x"}}`
		own    = `{"number":9,"user":{"login":"github-actions[bot]"}}`
	)
	for _, c := range []nightlyReportCase{
		{name: "a failure edits the workflow's issue", result: "failure", issues: "[" + others + "," + pull + "," + own + "]",
			want: []string{"issue edit 9"}, never: []string{" 7", " 8", "issue create"}},
		{name: "a failure opens one when only someone else's is labeled", result: "failure", issues: "[" + others + "," + pull + "]",
			want: []string{"issue create"}, never: []string{" 7", " 8"}},
		{name: "a pass closes the workflow's issue", result: "success", issues: "[" + others + "," + own + "]",
			want: []string{"issue close 9"}, never: []string{" 7"}},
		{name: "a pass leaves someone else's issue open", result: "success", issues: "[" + others + "]",
			never: []string{"issue close", "issue comment"}},
		{name: "only a demo failure edits the workflow's issue", result: "success", issues: "[" + own + "]", demo: "failure",
			want: []string{"issue edit 9"}, never: []string{"issue create", "issue close"}},
		{name: "only a signing-key failure edits the workflow's issue", result: "success", issues: "[" + own + "]", signingKey: "failure",
			want: []string{"issue edit 9"}, never: []string{"issue create", "issue close"}},
		{name: "only a CLI releases failure edits the workflow's issue", result: "success", issues: "[" + own + "]", cliReleases: "failure",
			want: []string{"issue edit 9"}, never: []string{"issue create", "issue close"}},
		{name: "only a holds failure edits the workflow's issue", result: "success", issues: "[" + own + "]", holds: "failure",
			want: []string{"issue edit 9"}, never: []string{"issue create", "issue close"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			calls := runNightlyReport(t, script, c)
			checkNightlyCalls(t, calls, c)
		})
	}
}

type nightlyReportCase struct {
	name, result, issues                 string
	demo, signingKey, cliReleases, holds string
	want, never                          []string
}

func runNightlyReport(t *testing.T, script string, c nightlyReportCase) string {
	t.Helper()
	dir := t.TempDir()
	bin, absErr := filepath.Abs(filepath.Join("testdata", "nightly"))
	if absErr != nil {
		t.Fatal(absErr)
	}
	if err := os.WriteFile(filepath.Join(dir, "report.sh"), []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(dir, "gh.log")
	// The runner's own bash flags for a run block.
	outcome := func(override string) string {
		if override != "" {
			return override
		}
		return c.result
	}
	cmd := exec.Command("bash", "--noprofile", "--norc", "-eo", "pipefail", filepath.Join(dir, "report.sh"))
	cmd.Env = append(os.Environ(),
		"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"GH_LOG="+log, "ISSUES="+c.issues, "GH_REPO=o/r", "RUN_ID=1", "RUN_URL=https://example.invalid/run/1",
		"DEMO="+outcome(c.demo), "SIGNING_KEY="+outcome(c.signingKey),
		"CLI_RELEASES="+outcome(c.cliReleases), "HOLDS="+outcome(c.holds))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("the report step failed: %v\n%s", err, out)
	}
	raw, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func checkNightlyCalls(t *testing.T, calls string, c nightlyReportCase) {
	t.Helper()
	for _, want := range c.want {
		if !strings.Contains(calls, want) {
			t.Errorf("no gh call with %q. Calls:\n%s", want, calls)
		}
	}
	for _, line := range strings.Split(strings.TrimSpace(calls), "\n") {
		if !strings.HasPrefix(line, "issue ") {
			continue
		}
		for _, never := range c.never {
			if strings.Contains(line, never) {
				t.Errorf("gh %s touches what it must not (%q)", line, never)
			}
		}
	}
}
