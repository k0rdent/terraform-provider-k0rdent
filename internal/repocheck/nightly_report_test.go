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

// fakeGH answers the report script's gh calls from ISSUES, applies --jq with
// the real jq as gh does, logs every call to GH_LOG, and fails on a call it
// doesn't know, so a changed lookup fails here instead of passing on an empty
// answer.
const fakeGH = `#!/usr/bin/env bash
printf '%s\n' "$*" >> "$GH_LOG"
case "$1 $2" in
  "api repos/o/r/issues?"*) data="$ISSUES" ;;
  "api repos/o/r/actions/runs/1/jobs") data='{"jobs":[{"name":"demo","conclusion":"failure","steps":[{"name":"run","conclusion":"failure"}]}]}' ;;
  "issue view") data='{"body":"<!-- failing: demo: run -->"}' ;;
  "issue create" | "issue edit" | "issue comment" | "issue close") exit 0 ;;
  *) echo "fake gh: no answer for: $*" >&2; exit 1 ;;
esac
filter=""
while [ "$#" -gt 0 ]; do
  if [ "$1" = "--jq" ]; then filter="$2"; fi
  shift
done
if [ -n "$filter" ]; then jq -r "$filter" <<<"$data"; else printf '%s\n' "$data"; fi
`

// The report step acts only on an issue the workflow opened. Anyone who can
// label an issue could otherwise have the nightly edit, comment on or close
// it.
func TestNightlyReportActsOnlyOnItsOwnIssue(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("jq"); err != nil {
		t.Fatal("this test needs jq, as the nightly's runner has")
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
		{"a failure edits the workflow's issue", "failure", "[" + others + "," + pull + "," + own + "]",
			[]string{"issue edit 9"}, []string{" 7", " 8", "issue create"}},
		{"a failure opens one when only someone else's is labeled", "failure", "[" + others + "," + pull + "]",
			[]string{"issue create"}, []string{" 7", " 8"}},
		{"a pass closes the workflow's issue", "success", "[" + others + "," + own + "]",
			[]string{"issue close 9"}, []string{" 7"}},
		{"a pass leaves someone else's issue open", "success", "[" + others + "]",
			nil, []string{"issue close", "issue comment"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			calls := runNightlyReport(t, script, c)
			checkNightlyCalls(t, calls, c)
		})
	}
}

type nightlyReportCase struct {
	name, result, issues string
	want, never          []string
}

func runNightlyReport(t *testing.T, script string, c nightlyReportCase) string {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(fakeGH), 0o700); err != nil { //nolint:gosec // a test shim
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "report.sh"), []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(dir, "gh.log")
	// The runner's own bash flags for a run block.
	cmd := exec.Command("bash", "--noprofile", "--norc", "-eo", "pipefail", filepath.Join(dir, "report.sh"))
	cmd.Env = append(os.Environ(),
		"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"GH_LOG="+log, "ISSUES="+c.issues, "GH_REPO=o/r", "RUN_ID=1", "RUN_URL=https://example.invalid/run/1",
		"DEMO="+c.result, "SIGNING_KEY="+c.result, "CLI_RELEASES="+c.result, "HOLDS="+c.result)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("the report step failed: %v\n%s", err, out)
	}
	raw, err := os.ReadFile(log) //nolint:gosec // the test's own log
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
