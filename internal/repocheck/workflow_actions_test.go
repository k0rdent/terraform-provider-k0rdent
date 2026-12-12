package repocheck

import (
	"cmp"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// workflowActionProblems refuses five things in .github/ under root:
//
//  1. A `uses:` that names a tag or a branch. A tag moves, and the job may
//     hold the App key or the signing key. Pin a full commit with a
//     `# vX.Y.Z` comment.
//  2. An actions/checkout that leaves its token in .git/config for every
//     later step. A job that needs more history asks for it with fetch-depth.
//  3. A signing job that leaves the keyring on the runner, or restores a Go
//     cache another job wrote, which the build trusts without rebuilding.
//  4. A release toolchain named anywhere but .go-release-version, or a `make
//     vulncheck` that doesn't scan under it. govulncheck only reports
//     standard library advisories for the Go it runs under.
//  5. A setup-terraform or setup-opentofu without an exact version.
//     Terraform or OpenTofu versions other than TESTING.md's two current
//     releases and one pinned Terraform compatibility line, a matrix check
//     name that doesn't show the version, or a job outside the matrix on an
//     older one.
func workflowActionProblems(root string) []string {
	w, err := readWorkflows(root)
	if err != nil {
		return []string{err.Error()}
	}
	var problems []string
	report := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	for _, f := range w.files {
		actionPinProblems(w, f, report)
		checkoutCredentialProblems(w, f, report)
	}
	signingCleanupProblems(w, report)
	releaseToolchainProblems(w, report)
	cliVersionProblems(w, "terraform", "hashicorp/setup-terraform", report)
	cliVersionProblems(w, "tofu", "opentofu/setup-opentofu", report)
	return problems
}

// reportFunc adds one problem to a check's list.
type reportFunc func(format string, args ...any)

// workflowFiles is every workflow and action file under root's .github, in
// path order, with its text.
type workflowFiles struct {
	root  string
	files []string
	text  map[string]string
}

func readWorkflows(root string) (workflowFiles, error) {
	w := workflowFiles{root: root, text: map[string]string{}}
	for _, dir := range []string{"workflows", "actions"} {
		err := filepath.WalkDir(filepath.Join(root, ".github", dir), func(path string, d os.DirEntry, err error) error {
			if errors.Is(err, fs.ErrNotExist) {
				return filepath.SkipDir
			}
			if err == nil && !d.IsDir() && (strings.HasSuffix(path, ".yml") || strings.HasSuffix(path, ".yaml")) {
				w.files = append(w.files, path)
			}
			return err
		})
		if err != nil {
			return w, err
		}
	}
	slices.Sort(w.files)
	if len(w.files) == 0 {
		return w, fmt.Errorf("no workflow files under %s/.github", root)
	}
	for _, f := range w.files {
		raw, err := os.ReadFile(f) //nolint:gosec // a workflow under root
		if err != nil {
			return w, err
		}
		w.text[f] = string(raw)
	}
	return w, nil
}

func (w workflowFiles) rel(f string) string {
	return filepath.ToSlash(strings.TrimPrefix(f, w.root+string(filepath.Separator)))
}

// workflow is the text of .github/workflows/name, if there is one.
func (w workflowFiles) workflow(name string) (string, bool) {
	text, ok := w.text[filepath.Join(w.root, ".github", "workflows", name)]
	return text, ok
}

// actionPinProblems is rule 1: every non-local action is a 40-hex commit
// with a version comment. Each `uses:` value is read, block or flow style,
// quoted or not. Any other line with a uses key is refused as unread, so an
// unknown layout fails instead of slipping past.
func actionPinProblems(w workflowFiles, f string, report reportFunc) {
	for n, line := range strings.Split(w.text[f], "\n") {
		if commentLine.MatchString(line) {
			continue
		}
		value, ok := usesValue(line)
		switch {
		case !ok && usesAnywhere.MatchString(" "+line):
			report("%s:%d has a uses key this check can't read. Write it as '- uses: owner/repo@<commit>  # vX.Y.Z'", w.rel(f), n+1)
		case !ok || isLocalAction(value):
		case !actionPin.MatchString(value):
			report("%s:%d uses %s, which is not a commit pin with a '# vX.Y.Z' comment", w.rel(f), n+1, value)
		}
	}
}

// usesValue is what a line's leading uses key names, block or flow style,
// and whether the line starts with one.
func usesValue(line string) (string, bool) {
	m := usesLead.FindStringIndex(line)
	if m == nil {
		return "", false
	}
	lead, value := line[:m[1]], line[m[1]:]
	if strings.Contains(lead, "{") {
		value = flowEnd.ReplaceAllString(value, "")
	}
	return strings.TrimSpace(value), true
}

func isLocalAction(value string) bool {
	return strings.HasPrefix(value, "./") || strings.HasPrefix(value, `"./`) || strings.HasPrefix(value, "'./")
}

// checkoutCredentialProblems is rule 2: every checkout says
// persist-credentials: false. Comments don't count.
func checkoutCredentialProblems(w workflowFiles, f string, report reportFunc) {
	for _, s := range workflowSteps(w.text[f]) {
		if usesAction("actions/checkout").MatchString(s.text) && !keyFalse("persist-credentials").MatchString(s.text) {
			report("%s:%d actions/checkout in job %s keeps its credentials. Add persist-credentials: false", w.rel(f), s.line, s.job)
		}
	}
}

var (
	alwaysRuns       = regexp.MustCompile(`if:\s*always\(\)`)
	killsGPGAgent    = regexp.MustCompile(`gpgconf --homedir "\$RUNNER_TEMP/gnupg" --kill`)
	removesKeyring   = regexp.MustCompile(`rm -rf "\$RUNNER_TEMP/gnupg"`)
	removesPassFile  = regexp.MustCompile(`rm -f "\$RUNNER_TEMP/gpg-passphrase"`)
	releaseGoVersion = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)
)

// cleansUpKeyring is a step that always stops gpg-agent and removes the
// keyring, however the job ends.
func cleansUpKeyring(s workflowStep) bool {
	return alwaysRuns.MatchString(s.text) && killsGPGAgent.MatchString(s.text) && removesKeyring.MatchString(s.text)
}

// firstStep is the line of the first step in job that cond accepts, or 0.
func firstStep(steps []workflowStep, job string, cond func(workflowStep) bool) int {
	for _, s := range steps {
		if s.job == job && cond(s) {
			return s.line
		}
	}
	return 0
}

// signingCleanupProblems is rule 3: a job that holds the signing key always
// removes the keyring before anything after it runs. In the release,
// upload-artifact follows signing.
func signingCleanupProblems(w workflowFiles, report reportFunc) {
	if check, ok := w.workflow("release-signing-check.yml"); ok {
		steps := workflowSteps(check)
		if firstStep(steps, "check-signing-key", cleansUpKeyring) == 0 {
			report("release-signing-check.yml check-signing-key has no 'if: always()' step that stops gpg-agent and removes $RUNNER_TEMP/gnupg")
		}
		if firstStep(steps, "check-signing-key", func(s workflowStep) bool {
			return alwaysRuns.MatchString(s.text) && removesPassFile.MatchString(s.text)
		}) == 0 {
			report("release-signing-check.yml check-signing-key has no 'if: always()' step that removes $RUNNER_TEMP/gpg-passphrase")
		}
	}

	dispatch, ok := w.workflow("release-dispatch.yml")
	if !ok {
		return
	}
	const signing = "build-signed-artifacts"
	steps := workflowSteps(dispatch)
	// Steps are compared by the line their "- " is on, so the order of
	// the cleanup and the upload can be compared.
	cleanup := firstStep(steps, signing, cleansUpKeyring)
	upload := firstStep(steps, signing, func(s workflowStep) bool {
		return usesAction("actions/upload-artifact").MatchString(s.text)
	})
	switch {
	case cleanup == 0:
		report("release-dispatch.yml build-signed-artifacts has no 'if: always()' step that stops gpg-agent and removes $RUNNER_TEMP/gnupg")
	case upload != 0 && cleanup > upload:
		report("release-dispatch.yml build-signed-artifacts removes the keyring after upload-artifact runs")
	}
	// setup-go caches unless told not to, so the setting has to be there.
	for _, s := range steps {
		if s.job == signing && usesAction("actions/setup-go").MatchString(s.text) && !keyFalse("cache").MatchString(s.text) {
			report("release-dispatch.yml:%d build-signed-artifacts sets up Go with a cache. Add cache: false", s.line)
		}
	}
}

// releaseToolchainProblems is rule 4: one release toolchain, and the
// vulnerability gate scans it. A missing file holds no version, which is the
// problem reported.
func releaseToolchainProblems(w workflowFiles, report reportFunc) {
	releaseGo, err := os.ReadFile(filepath.Join(w.root, ".go-release-version")) //nolint:gosec // a file under root
	if err != nil || !releaseGoVersion.MatchString(strings.Join(strings.Fields(string(releaseGo)), "")) {
		report(".go-release-version is missing or doesn't hold one Go version such as 1.27.2")
	}
	for _, f := range w.files {
		goVersionProblems(w, f, report)
	}
	releaseSetupGoProblems(w, report)
	vulncheckProblems(w, report)
}

// goVersionProblems refuses any go-version but the workflow's GO_VERSION, a
// number or a word like stable, which is a second place the toolchain is
// decided.
func goVersionProblems(w workflowFiles, f string, report reportFunc) {
	for n, line := range strings.Split(w.text[f], "\n") {
		if commentLine.MatchString(line) {
			continue
		}
		s := trailingComment.ReplaceAllString(" "+line, "")
		m := goVersionKey.FindStringIndex(s)
		if m == nil {
			continue
		}
		if v := s[m[1]:]; !goVersionFromEnv.MatchString(v) {
			report("%s:%d sets go-version to '%s'. Use ${{ env.GO_VERSION }} or go-version-file: .go-release-version", w.rel(f), n+1, strings.TrimSpace(v))
		}
	}
}

// releaseSetupGoProblems: every setup-go in the release workflow reads the
// file, and nothing else. setup-go prefers go-version over go-version-file
// when a step sets both.
func releaseSetupGoProblems(w workflowFiles, report reportFunc) {
	dispatch, ok := w.workflow("release-dispatch.yml")
	if !ok {
		return
	}
	readsFile := regexp.MustCompile(`go-version-file["']?\s*:\s*["']?\.go-release-version`)
	setsVersion := regexp.MustCompile(`go-version["']?\s*:`)
	for _, s := range workflowSteps(dispatch) {
		if usesAction("actions/setup-go").MatchString(s.text) && (!readsFile.MatchString(s.text) || setsVersion.MatchString(s.text)) {
			report("release-dispatch.yml:%d sets up Go without reading go-version-file: .go-release-version alone", s.line)
		}
	}
}

// vulncheckProblems: make vulncheck runs govulncheck under the release Go as
// well as the CI one, and the CI vulncheck job runs make vulncheck.
func vulncheckProblems(w workflowFiles, report reportFunc) {
	makefile, err := os.ReadFile(filepath.Join(w.root, "Makefile")) //nolint:gosec // a file under root
	if err != nil {
		report("Makefile can't be read: %v", err)
	}
	if !regexp.MustCompile(`(?m)^RELEASE_GO_VERSION\s*[:?]?=.*\.go-release-version`).Match(makefile) {
		report("Makefile doesn't read RELEASE_GO_VERSION from .go-release-version")
	}
	if !strings.Contains(sectionAfter(string(makefile), regexp.MustCompile(`^vulncheck:`), regexp.MustCompile(`^[^\t]`)),
		"GOTOOLCHAIN=go$(RELEASE_GO_VERSION) go run golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION)") {
		report("make vulncheck doesn't scan under the release toolchain (GOTOOLCHAIN=go$(RELEASE_GO_VERSION))")
	}
	ci, _ := w.workflow("ci.yml")
	if !regexp.MustCompile(`(?m)run:\s*make vulncheck\s*$`).MatchString(
		sectionAfter(ci, regexp.MustCompile(`^  vulncheck:`), regexp.MustCompile(`^  [A-Za-z0-9_-]+:`))) {
		report("ci.yml's vulncheck job doesn't run make vulncheck")
	}
}

// cliVersionProblems is rule 5 for one CLI: Terraform or OpenTofu pinned to
// exact versions. Each runs the two releases TESTING.md names: an acceptance
// matrix of both, its check names showing which, and every other job on the
// newer one. Which releases are newest needs the network, so the nightly's
// make cli-releases-check holds that, not this.
func cliVersionProblems(w workflowFiles, name, action string, report reportFunc) {
	key := name + "_version"
	pinnedKey := regexp.MustCompile(key + `["']?\s*:\s*(["']?[0-9]+\.[0-9]+\.[0-9]+["']?(\s|$)|\$\{\{\s*matrix\.` + name + `\s*\}\})`)
	var pinned, listed []string
	for _, f := range w.files {
		for _, s := range workflowSteps(w.text[f]) {
			if usesAction(action).MatchString(s.text) && !pinnedKey.MatchString(s.text) {
				report("%s:%d uses %s but doesn't pin %s to an exact version such as 1.2.3", w.rel(f), s.line, action, key)
			}
		}
		pinned = append(pinned, pinnedVersions(w.text[f], key)...)
		listed = append(listed, matrixVersions(w, f, name, key, report)...)
	}
	judgeCLIVersions(name, pinned, listed, report)
}

// pinnedVersions is every literal value of key in a workflow, outside
// comments. A ${{ }} expression isn't a pin.
func pinnedVersions(text, key string) []string {
	pinnedLine := regexp.MustCompile(`^\s*["']?` + key + `["']?\s*:\s*`)
	var pinned []string
	for _, line := range strings.Split(text, "\n") {
		if commentLine.MatchString(line) {
			continue
		}
		s := trailingComment.ReplaceAllString(line, "")
		m := pinnedLine.FindStringIndex(s)
		if m == nil {
			continue
		}
		if v := strings.Map(dropQuotesAndSpace, s[m[1]:]); !strings.HasPrefix(v, "${{") {
			pinned = append(pinned, v)
		}
	}
	return pinned
}

// matrixVersions is every exact version a matrix job of f lists for name,
// reporting a job whose name hides the version or whose list isn't one.
func matrixVersions(w workflowFiles, f, name, key string, report reportFunc) []string {
	var listed []string
	for _, j := range matrixJobs(w.text[f], name, key) {
		if !j.named {
			report("%s:%d runs %s from its matrix, but its name doesn't show ${{ matrix.%s }}", w.rel(f), j.line, name, name)
		}
		if len(j.list) == 0 {
			report("%s:%d runs %s from its matrix, but matrix.%s isn't a [\"1.2.3\", ...] list", w.rel(f), j.line, name, name)
		}
		for _, entry := range j.list {
			if exactVersion.MatchString(entry) {
				listed = append(listed, entry)
			} else {
				report("%s:%d lists %s %q, not an exact version such as 1.2.3", w.rel(f), j.line, name, entry)
			}
		}
	}
	return listed
}

// judgeCLIVersions holds the versions found to TESTING.md's rule: two
// adjacent current releases, plus one pinned Terraform line, and every job
// outside the matrix on the newer one.
func judgeCLIVersions(name string, pinned, listed []string, report reportFunc) {
	versions := slices.Compact(slices.SortedFunc(slices.Values(slices.Concat(pinned, listed)), compareVersions))
	versions = slices.DeleteFunc(versions, func(v string) bool { return v == "" })
	if len(versions) <= 1 {
		return
	}
	allowed := 2
	if name == "terraform" {
		allowed = 3
	}
	if len(versions) > allowed {
		report("the workflows pin %d %s versions (%s), and TESTING.md allows two current releases and one pinned Terraform release",
			len(versions), name, strings.Join(versions, " "))
	}
	first := 0
	if len(versions) == 3 && name == "terraform" {
		first = 1
	}
	older, newer := versions[first], versions[len(versions)-1]
	om, on := majorMinor(older)
	nm, nn := majorMinor(newer)
	if om != nm || nn-on != 1 {
		report("the workflows pin %s %s and %s, which aren't two adjacent minor releases", name, older, newer)
	}
	for _, v := range pinned {
		if v != newer {
			report("a job outside the acceptance matrix pins %s %s, not the newer release, %s", name, v, newer)
		}
	}
}

var (
	commentLine      = regexp.MustCompile(`^\s*(#|$)`)
	trailingComment  = regexp.MustCompile(`\s#.*$`)
	usesLead         = regexp.MustCompile(`^\s*(-\s+)?(\{\s*)?["']?uses["']?\s*:\s*`)
	flowEnd          = regexp.MustCompile(`\s*\}.*$`)
	usesAnywhere     = regexp.MustCompile(`[^A-Za-z0-9_-]["']?uses["']?\s*:`)
	actionPin        = regexp.MustCompile(`^[^@\s]+@[0-9a-f]{40}\s+#\s*v[0-9]+\.[0-9]+\.[0-9]+(\s|$)`)
	goVersionKey     = regexp.MustCompile(`[^A-Za-z0-9_-]["']?go-version["']?\s*:\s*`)
	goVersionFromEnv = regexp.MustCompile(`^["']?\$\{\{\s*env\.GO_VERSION\s*\}\}["']?\s*([,}].*)?$`)
	exactVersion     = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)
)

func usesAction(action string) *regexp.Regexp {
	return regexp.MustCompile(`uses["']?\s*:\s*["']?` + regexp.QuoteMeta(action) + `@`)
}

func keyFalse(key string) *regexp.Regexp {
	return regexp.MustCompile(key + `["']?\s*:\s*["']?false`)
}

func dropQuotesAndSpace(r rune) rune {
	if r == '"' || r == '\'' || r == ' ' || r == '\t' {
		return -1
	}
	return r
}

// workflowStep is one step of a workflow: the line its "- " is on, its job
// ("-" outside jobs:), and its text with comments stripped. A step runs to
// the next line indented no deeper than its dash.
type workflowStep struct {
	line int
	job  string
	text string
}

func workflowSteps(workflow string) []workflowStep {
	var steps []workflowStep
	var jobs jobTracker
	var open bool
	var dash int
	var cur workflowStep
	for n, line := range strings.Split(workflow, "\n") {
		if commentLine.MatchString(line) {
			continue
		}
		indent := len(line) - len(strings.TrimLeft(line, " "))
		if open && indent <= dash {
			steps = append(steps, cur)
			open = false
		}
		jobs.next(line)
		if !open && strings.HasPrefix(strings.TrimLeft(line, " "), "- ") {
			job := cmp.Or(jobs.job, "-")
			open, dash, cur = true, indent, workflowStep{line: n + 1, job: job}
		}
		if open {
			cur.text += "\n" + trailingComment.ReplaceAllString(line, "")
		}
	}
	if open {
		steps = append(steps, cur)
	}
	return steps
}

// jobTracker follows which job of a workflow each line is in, read top to
// bottom. job is empty until the first job under jobs:.
type jobTracker struct {
	inJobs bool
	job    string
}

var jobKeyLine = regexp.MustCompile(`^  [A-Za-z0-9_-]+:\s*$`)

// next reads one line and reports whether it starts a job.
func (j *jobTracker) next(line string) bool {
	if j.inJobs && jobKeyLine.MatchString(line) {
		j.job = strings.TrimSuffix(strings.Fields(line)[0], ":")
		return true
	}
	if strings.HasPrefix(line, "jobs:") {
		j.inJobs = true
	}
	return false
}

// sectionAfter is the lines after the first that start matches, up to the
// first that end matches.
func sectionAfter(text string, start, end *regexp.Regexp) string {
	var section []string
	on := false
	for _, line := range strings.Split(text, "\n") {
		switch {
		case !on && start.MatchString(line):
			on = true
		case on && end.MatchString(line):
			return strings.Join(section, "\n")
		case on:
			section = append(section, line)
		}
	}
	return strings.Join(section, "\n")
}

type matrixJob struct {
	line       int
	named      bool
	list       []string
	fromMatrix bool
}

// matrixJobs is each job in workflow that takes key from matrix.name: its
// line, whether its name shows the version, and the matrix list.
func matrixJobs(workflow, name, key string) []matrixJob {
	var jobs []matrixJob
	var cur matrixJob
	var tracker jobTracker
	flush := func() {
		if tracker.job != "" && cur.fromMatrix {
			jobs = append(jobs, cur)
		}
	}
	list := regexp.MustCompile(`^\s+` + name + `:\s*\[([^\]]*)\]?`)
	fromMatrix := regexp.MustCompile(key + `["']?\s*:\s*\$\{\{\s*matrix\.` + name)
	for n, line := range strings.Split(workflow, "\n") {
		if commentLine.MatchString(line) {
			continue
		}
		s := trailingComment.ReplaceAllString(line, "")
		if tracker.job != "" && jobKeyLine.MatchString(s) {
			flush()
		}
		switch {
		case tracker.next(s):
			cur = matrixJob{line: n + 1}
		case tracker.job != "":
			cur.read(s, name, list, fromMatrix)
		}
	}
	flush()
	return jobs
}

// read takes what one line of a job says about its matrix.
func (j *matrixJob) read(s, name string, list, fromMatrix *regexp.Regexp) {
	if strings.HasPrefix(s, "    name:") && strings.Contains(s, "matrix."+name) {
		j.named = true
	}
	if m := list.FindStringSubmatch(s); m != nil {
		j.list = slices.DeleteFunc(strings.Split(strings.Map(dropQuotesAndSpace, m[1]), ","), func(e string) bool { return e == "" })
	}
	if fromMatrix.MatchString(s) {
		j.fromMatrix = true
	}
}

// compareVersions orders versions as sort -V does for the ones a workflow
// holds: each dot-separated part by number when both parts are numbers.
func compareVersions(a, b string) int {
	ap, bp := strings.Split(a, "."), strings.Split(b, ".")
	for i := range min(len(ap), len(bp)) {
		x, xerr := strconv.Atoi(ap[i])
		y, yerr := strconv.Atoi(bp[i])
		if xerr == nil && yerr == nil {
			if c := cmp.Compare(x, y); c != 0 {
				return c
			}
			continue
		}
		if c := strings.Compare(ap[i], bp[i]); c != 0 {
			return c
		}
	}
	return cmp.Compare(len(ap), len(bp))
}

// majorMinor is a version's first two numbers, or -1 for one that isn't a
// number, which is never adjacent to anything.
func majorMinor(v string) (int, int) {
	parts := append(strings.Split(v, "."), "", "")
	major, err := strconv.Atoi(parts[0])
	if err != nil {
		return -1, -10
	}
	minor, err := strconv.Atoi(parts[1])
	if err != nil {
		return major, -10
	}
	return major, minor
}

func TestWorkflowActionsPassThisRepository(t *testing.T) {
	t.Parallel()
	if problems := workflowActionProblems(repoRoot(t)); len(problems) > 0 {
		t.Fatalf("workflow actions: %d problem(s):\n%s", len(problems), strings.Join(problems, "\n"))
	}
}

// Each refusal still fires: .github/, the Makefile and .go-release-version
// are copied, and one fix at a time undone. A gate that passes everything
// looks the same as one that works until the day it's needed.
type workflowEdit struct{ file, pattern, replace string }

func TestWorkflowActionsRefuse(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	for _, c := range []struct {
		name  string
		edits []workflowEdit
		want  string
	}{
		{"a tag pin", []workflowEdit{{"workflows/ci.yml", `uses: actions/setup-go@[0-9a-f]{40}\s+# v[0-9.]+`, "uses: actions/setup-go@v5"}}, "uses actions/setup-go@v5"},
		// The same tag pin in a flow mapping, behind a quoted key, and in a
		// shape the parser doesn't know, which it has to refuse instead of
		// skipping.
		{"a tag pin in a flow mapping", []workflowEdit{{"workflows/ci.yml", `- uses: actions/setup-go@[0-9a-f]{40}\s+# v[0-9.]+`, "- { uses: actions/setup-go@v5 }"}}, "uses actions/setup-go@v5"},
		{"a tag pin behind a quoted key", []workflowEdit{{"workflows/nightly.yml", `- uses: actions/setup-go@[0-9a-f]{40}\s+# v[0-9.]+`, `- "uses": evil/action@main`}}, "uses evil/action@main"},
		{"a uses key the parser can't read", []workflowEdit{{"workflows/nightly.yml", `- uses: actions/setup-go@[0-9a-f]{40}\s+# v[0-9.]+`, "- { name: Go, uses: evil/action@main }"}}, "has a uses key this check can't read"},
		{"a commit pin with no version comment", []workflowEdit{{"workflows/ci.yml", `(uses: hashicorp/setup-terraform@[0-9a-f]{40})\s+# v[0-9.]+`, "${1}"}}, "hashicorp/setup-terraform@"},
		{"a checkout that keeps its token", []workflowEdit{{"workflows/nightly.yml", `\n\s+persist-credentials: false\n`, "\n"}}, "keeps its credentials"},
		// The release tag validation was the one job allowed to keep its
		// token. It no longer is: its checkout fetches the history it needs
		// up front.
		{"the tag validation's checkout keeps its token", []workflowEdit{{"workflows/release-dispatch.yml", `(ref: main\n\s+fetch-depth: 0)\n\s+persist-credentials: false\n`, "${1}\n"}}, "in job validate-release-tag keeps its credentials"},
		// The setting only in a comment, which YAML ignores.
		{"persist-credentials: false only in a comment", []workflowEdit{{"workflows/nightly.yml", `\n(\s+)persist-credentials: false\n`, "\n${1}fetch-depth: 0  # persist-credentials: false\n"}}, "keeps its credentials"},
		{"a signing job that keeps its keyring", []workflowEdit{{"workflows/release-dispatch.yml", `rm -rf "\$RUNNER_TEMP/gnupg"`, "true"}}, "removes $RUNNER_TEMP/gnupg"},
		// The directory removed, with gpg-agent left running and holding the key.
		{"a signing job that leaves gpg-agent running", []workflowEdit{{"workflows/release-dispatch.yml", `\n[^\n]*gpgconf --homedir "\$RUNNER_TEMP/gnupg" --kill[^\n]*`, ""}}, "stops gpg-agent"},
		// The cleanup step moved below the upload, which runs with the key
		// still there.
		{"a keyring removed after upload-artifact", []workflowEdit{{"workflows/release-dispatch.yml", `(?s)(      - name: Remove the signing keyring\n.*?rm -rf "\$RUNNER_TEMP/gnupg"\n)(.*)\z`, "${2}${1}"}}, "after upload-artifact runs"},
		// The signing check holds the same key, so it has to clean up the
		// same way.
		{"a signing check that keeps its keyring", []workflowEdit{{"workflows/release-signing-check.yml", `rm -rf "\$RUNNER_TEMP/gnupg"`, "true"}}, "check-signing-key has no 'if: always()' step that stops gpg-agent"},
		{"a signing check that leaves gpg-agent running", []workflowEdit{{"workflows/release-signing-check.yml", `\n[^\n]*gpgconf --homedir "\$RUNNER_TEMP/gnupg" --kill[^\n]*`, ""}}, "check-signing-key has no 'if: always()' step that stops gpg-agent"},
		// The cleanup only when the check passed, which is when it matters
		// least.
		{"a signing check whose cleanup can be skipped", []workflowEdit{{"workflows/release-signing-check.yml", `(- name: Remove the signing keyring\n\s+)if: always\(\)`, "${1}if: success()"}}, "check-signing-key has no 'if: always()' step that stops gpg-agent"},
		{"a signing check that keeps the passphrase file", []workflowEdit{{"workflows/release-signing-check.yml", `rm -f "\$RUNNER_TEMP/gpg-passphrase"`, "true"}}, "removes $RUNNER_TEMP/gpg-passphrase"},
		// The signing job restoring a module and build cache another job
		// wrote, both by saying so and by leaving setup-go's default on.
		{"a signing job that restores a cache", []workflowEdit{{"workflows/release-dispatch.yml", `(go-version-file: \.go-release-version\n\s+cache:) false(\n\s+# goreleaser shells out)`, "${1} true${2}"}}, "sets up Go with a cache"},
		{"a signing job on setup-go's default cache", []workflowEdit{{"workflows/release-dispatch.yml", `(go-version-file: \.go-release-version)\n\s+cache: false\n(\s+# goreleaser shells out)`, "${1}\n${2}"}}, "sets up Go with a cache"},
		// The release toolchain written into a CI job, where it can drift
		// from the file.
		{"a literal release Go version", []workflowEdit{{"workflows/ci.yml", `go-version-file: \.go-release-version`, `go-version: "1.27.2"`}}, `sets go-version to '"1.27.2"'`},
		// A word in place of a number decides the toolchain just as much.
		{"go-version: stable", []workflowEdit{{"workflows/nightly.yml", `go-version: \$\{\{ env.GO_VERSION \}\}`, "go-version: stable"}}, "sets go-version to 'stable'"},
		// The signing job back on its own GO_VERSION.
		{"a release build that doesn't read .go-release-version", []workflowEdit{{"workflows/release-dispatch.yml", `(go-version-file: \.go-release-version)(\n\s+cache: false\n\s+# goreleaser)`, "go-version: $${{ env.GO_VERSION }}${2}"}}, "without reading go-version-file"},
		{"a release version file without a version", []workflowEdit{{"../.go-release-version", `(?s).*`, "stable\n"}}, ".go-release-version is missing"},
		// The bug this check exists for: vulncheck under the CI Go alone.
		{"a vulncheck that skips the release toolchain", []workflowEdit{{"../Makefile", `(?m)^\tGOTOOLCHAIN=go\$\(RELEASE_GO_VERSION\) go run golang.org/x/vuln[^\n]*\n`, ""}}, "doesn't scan under the release toolchain"},
		{"a release Go version not read from its file", []workflowEdit{{"../Makefile", `(?m)^RELEASE_GO_VERSION \?= .*$`, "RELEASE_GO_VERSION ?= 1.27.2"}}, "doesn't read RELEASE_GO_VERSION from .go-release-version"},
		{"a vulncheck job that doesn't run make vulncheck", []workflowEdit{{"workflows/ci.yml", `run: make vulncheck`, "run: go vet ./..."}}, "vulncheck job doesn't run make vulncheck"},
		// An unpinned CLI. setup-terraform and setup-opentofu install the
		// latest release when no version is named, so a run is measured
		// against whatever shipped that day, and a red nightly can't be told
		// from a new CLI.
		{"a setup-terraform with no version", []workflowEdit{{"workflows/nightly.yml", `\n\s+terraform_version: "[^"]*"`, ""}}, "doesn't pin terraform_version"},
		{"a setup-opentofu with no version", []workflowEdit{{"workflows/nightly.yml", `\n\s+tofu_version: "[^"]*"`, ""}}, "doesn't pin tofu_version"},
		// A range is no pin either.
		{"a terraform_version range", []workflowEdit{{"workflows/ci.yml", `terraform_version: "[0-9][^"]*"`, `terraform_version: "~1.16"`}}, "doesn't pin terraform_version"},
		{"a terraform matrix range", []workflowEdit{{"workflows/ci.yml", `terraform: \["1\.16\.\d+"`, `terraform: ["1.16.*"`}}, `lists terraform "1.16.*"`},
		// Two versions under one check name measure two things and report one.
		{"a matrix check name without its version", []workflowEdit{{"workflows/ci.yml", `(?m)^(    name: [^\n]*acceptance under Terraform) \$\{\{ matrix\.terraform \}\}("?)$`, "${1}${2}"}}, "doesn't show"},
		// The newest two stay adjacent. One older Terraform line can stay
		// pinned, and this repository's own matrix proves that case passes.
		{"four terraform versions", []workflowEdit{{"workflows/ci.yml", `terraform: \["1\.16\.\d+",`, `terraform: ["1.14.9", "1.16.7",`}}, "TESTING.md allows two current releases and one pinned Terraform release"},
		{"terraform versions two minors apart", []workflowEdit{{"workflows/ci.yml", `terraform: \["1\.16\.\d+"`, `terraform: ["1.15.9"`}}, "aren't two adjacent minor releases"},
		{"two patches of one minor", []workflowEdit{{"workflows/ci.yml", `terraform: \["1\.16\.\d+"`, `terraform: ["1.17.0"`}}, "aren't two adjacent minor releases"},
		// A job outside the matrix on the older release tests what the
		// matrix already covers and skips the newer one.
		{"a job outside the matrix on the older release", []workflowEdit{{"workflows/nightly.yml", `terraform_version: "[^"]*"`, `terraform_version: "1.16.7"`}}, "not the newer release"},
		// OpenTofu follows the same rule, with its own matrix.
		{"a tofu matrix range", []workflowEdit{{"workflows/ci.yml", `tofu: \["1\.12\.\d+"`, `tofu: ["1.12.*"`}}, `lists tofu "1.12.*"`},
		{"a tofu matrix check name without its version", []workflowEdit{{"workflows/ci.yml", `(?m)^(    name: [^\n]*acceptance under OpenTofu) \$\{\{ matrix\.tofu \}\}("?)$`, "${1}${2}"}}, "doesn't show ${{ matrix.tofu }}"},
		{"three tofu versions", []workflowEdit{{"workflows/ci.yml", `tofu: \["1\.12\.\d+",`, `tofu: ["1.11.6", "1.12.12",`}}, "pin 3 tofu versions"},
		{"tofu versions two minors apart", []workflowEdit{{"workflows/ci.yml", `tofu: \["1\.12\.\d+"`, `tofu: ["1.11.6"`}}, "pin tofu 1.11.6 and "},
		{"a tofu job outside the matrix on the older release", []workflowEdit{{"workflows/nightly.yml", `tofu_version: "[^"]*"`, `tofu_version: "1.12.12"`}}, "pins tofu 1.12.12, not the newer release"},
		{"no workflows at all", []workflowEdit{{"workflows", "", ""}}, "no workflow files under"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			work := editWorkflowFixture(t, root, c.edits)
			problems := workflowActionProblems(work)
			if !slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, c.want) }) {
				t.Fatalf("no problem says %q; got:\n%s", c.want, strings.Join(problems, "\n"))
			}
		})
	}
}

func editWorkflowFixture(t *testing.T, root string, edits []workflowEdit) string {
	t.Helper()
	work := t.TempDir()
	if err := os.CopyFS(filepath.Join(work, ".github"), os.DirFS(filepath.Join(root, ".github"))); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"Makefile", ".go-release-version"} {
		raw, err := os.ReadFile(filepath.Join(root, f)) //nolint:gosec // a file in this repository
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(work, f), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, e := range edits {
		path := filepath.Join(work, ".github", e.file)
		if e.pattern == "" {
			if err := os.RemoveAll(path); err != nil {
				t.Fatal(err)
			}
			continue
		}
		editFirst(t, path, e.pattern, e.replace)
	}
	return work
}

// editFirst replaces the first match of pattern in the file at path, and
// fails when nothing matches, since an edit that changes nothing tests
// nothing.
func editFirst(t *testing.T, path, pattern, replace string) {
	t.Helper()
	raw, err := os.ReadFile(path) //nolint:gosec // a copy in a test directory
	if err != nil {
		t.Fatal(err)
	}
	rx := regexp.MustCompile(pattern)
	m := rx.FindSubmatchIndex(raw)
	if m == nil {
		t.Fatalf("%s: %s matches nothing, so the case tests nothing", path, pattern)
	}
	out := append(append(append([]byte{}, raw[:m[0]]...), rx.Expand(nil, []byte(replace), raw, m)...), raw[m[1]:]...)
	if err := os.WriteFile(path, out, 0o600); err != nil {
		t.Fatal(err)
	}
}

var cliReleaseIndexes = flag.String("cli-releases", "",
	`make cli-releases-check: "fetch" reads both release sites, or "TERRAFORM_INDEX,TOFU_INDEX" names the indexes as files`)

// cliIndexes are where each CLI's releases are listed, and how to read the
// version names out of each project's own format.
var cliIndexes = []struct {
	name, key, url string
	versions       func([]byte) ([]string, error)
}{
	{"Terraform", "terraform", "https://releases.hashicorp.com/terraform/index.json", func(raw []byte) ([]string, error) {
		var index struct{ Versions map[string]json.RawMessage }
		err := json.Unmarshal(raw, &index)
		return slices.Collect(maps.Keys(index.Versions)), err
	}},
	{"OpenTofu", "tofu", "https://get.opentofu.org/tofu/api.json", func(raw []byte) ([]string, error) {
		var index struct{ Versions []struct{ ID string } }
		err := json.Unmarshal(raw, &index)
		var ids []string
		for _, v := range index.Versions {
			ids = append(ids, v.ID)
		}
		return ids, err
	}},
}

// cliReleaseProblems holds the two newest entries of each `terraform: [...]`
// and `tofu: [...]` matrix in the workflow ci to the two newest releases in
// that CLI's index: the newest patch of the newest minor and of the minor
// before it. TESTING.md has the rule and how to move the pins.
// workflowActionProblems bounds any older pinned line.
func cliReleaseProblems(ci string, indexes [2][]byte) (problems, passes []string) {
	workflow, err := os.ReadFile(ci) //nolint:gosec // the workflow holding the matrices
	if err != nil {
		return []string{err.Error()}, nil
	}
	for i, c := range cliIndexes {
		names, err := c.versions(indexes[i])
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s's release index doesn't parse: %v", c.name, err))
			continue
		}
		want := newestStableReleases(names)
		if want == "" {
			problems = append(problems, fmt.Sprintf("no stable releases in %s's release index", c.name))
			continue
		}
		m := regexp.MustCompile(`(?m)^\s*` + c.key + `:\s*\[(.*)\].*$`).FindSubmatch(workflow)
		if m == nil {
			problems = append(problems, fmt.Sprintf("no %s: [...] matrix in %s", c.key, ci))
			continue
		}
		listed := strings.Split(strings.NewReplacer(`"`, "", "'", "", " ", "").Replace(string(m[1])), ",")
		slices.SortFunc(listed, compareVersions)
		if have := strings.Join(listed[max(0, len(listed)-2):], " "); have != want {
			problems = append(problems, fmt.Sprintf("%s's two newest releases are %s, and ci.yml's acceptance matrix tests %s. "+
				"Move the pins as TESTING.md says: the matrix to both, every other %s_version to the newer one.", c.name, want, have, c.key))
		} else {
			passes = append(passes, fmt.Sprintf("ci.yml tests %s, %s's two newest releases", have, c.name))
		}
	}
	return problems, passes
}

func newestStableReleases(names []string) string {
	names = slices.DeleteFunc(names, func(v string) bool { return !exactVersion.MatchString(v) })
	slices.SortFunc(names, compareVersions)
	var newest []string
	for j, v := range names {
		if j+1 == len(names) || strings.Join(strings.Split(names[j+1], ".")[:2], ".") != strings.Join(strings.Split(v, ".")[:2], ".") {
			newest = append(newest, v)
		}
	}
	return strings.Join(newest[max(0, len(newest)-2):], " ")
}

// The nightly's check. It reads releases.hashicorp.com and get.opentofu.org,
// so only make cli-releases-check runs it. CI_WORKFLOW names another
// workflow than ci.yml.
func TestCLIReleasesAreTheNewestTwo(t *testing.T) {
	if *cliReleaseIndexes == "" {
		t.Skip("not run: make cli-releases-check runs it with -cli-releases")
	}
	var indexes [2][]byte
	files := strings.Split(*cliReleaseIndexes, ",")
	for i, c := range cliIndexes {
		var err error
		switch {
		case *cliReleaseIndexes == "fetch":
			// A pool of its own, not http.DefaultTransport, which another
			// caller's CloseIdleConnections can break a request on.
			client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyFromEnvironment}, Timeout: time.Minute}
			var resp *http.Response
			if resp, err = client.Get(c.url); err == nil { //nolint:noctx // one fetch, with the client's timeout
				indexes[i], err = io.ReadAll(resp.Body)
				_ = resp.Body.Close()
			}
		case len(files) == 2:
			indexes[i], err = os.ReadFile(files[i])
		default:
			t.Fatalf("-cli-releases is %q, not fetch or two index files", *cliReleaseIndexes)
		}
		if err != nil {
			t.Fatalf("couldn't read %s's release index: %v", c.name, err)
		}
	}
	problems, passes := cliReleaseProblems(cmp.Or(os.Getenv("CI_WORKFLOW"), filepath.Join(repoRoot(t), ".github", "workflows", "ci.yml")), indexes)
	for _, p := range passes {
		t.Log(p)
	}
	for _, p := range problems {
		t.Error(p)
	}
}

// The check passes matrices of the two newest Terraform and OpenTofu releases
// and refuses one that's behind, after a new patch or a new minor.
func TestCLIReleasesRefuse(t *testing.T) {
	t.Parallel()
	ci := filepath.Join(t.TempDir(), "ci.yml")
	matrix := func(terraform, tofu string) {
		if err := os.WriteFile(ci, fmt.Appendf(nil, "        terraform: [%s]\n        tofu: [%s]\n", terraform, tofu), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var indexes [2][]byte
	// HashiCorp's index keys versions by name. OpenTofu's lists {id, files}.
	terraform := func(versions ...string) {
		indexes[0] = fmt.Appendf(nil, `{"name": "terraform", "versions": {%s}}`, strings.Join(slices.Collect(func(yield func(string) bool) {
			for _, v := range versions {
				yield(strconv.Quote(v) + ": {}")
			}
		}), ", "))
	}
	tofu := func(versions ...string) {
		var entries []string
		for _, v := range versions {
			entries = append(entries, fmt.Sprintf(`{"id": %q, "files": []}`, v))
		}
		indexes[1] = []byte(`{"versions": [` + strings.Join(entries, ", ") + `]}`)
	}
	check := func(what string, wants ...string) {
		t.Helper()
		problems, _ := cliReleaseProblems(ci, indexes)
		if (len(wants) == 0) != (len(problems) == 0) {
			t.Fatalf("%s: problems %q", what, problems)
		}
		for _, want := range wants {
			if !slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, want) }) {
				t.Fatalf("%s: no problem says %q: %q", what, want, problems)
			}
		}
	}

	matrix(`"1.16.7", "1.17.1"`, `"1.12.12", "1.13.9"`)
	// Older minors and pre-releases of the next one don't count.
	terraform("1.15.9", "1.16.6", "1.16.7", "1.17.0", "1.17.1", "1.18.0-alpha20261104", "1.18.0-rc1")
	tofu("1.11.6", "1.12.11", "1.12.12", "1.13.9", "1.14.0-beta1")
	check("the two newest releases")
	// Version order, not text order: 1.16.10 is newer than 1.16.9.
	matrix(`"1.16.10", "1.17.1"`, `"1.12.12", "1.13.9"`)
	terraform("1.16.9", "1.16.10", "1.17.1")
	check("1.16.10 after 1.16.9")
	// An older compatibility line stays pinned while the current pair moves.
	matrix(`"1.15.5", "1.16.10", "1.17.1"`, `"1.12.12", "1.13.9"`)
	check("a pinned Terraform compatibility line")

	matrix(`"1.16.7", "1.17.1"`, `"1.12.12", "1.13.9"`)
	terraform("1.16.7", "1.17.0", "1.17.1", "1.17.2")
	check("a terraform matrix behind a new patch", "Terraform's two newest releases are 1.16.7 1.17.2")
	terraform("1.16.7", "1.17.1", "1.18.0")
	check("a terraform matrix behind a new minor", "Terraform's two newest releases are 1.17.1 1.18.0")
	terraform("1.18.0-rc1")
	check("a terraform index with no stable release", "no stable releases in Terraform's")
	terraform("1.16.7", "1.17.1")
	tofu("1.12.12", "1.13.9", "1.13.10")
	check("a tofu matrix behind a new patch", "OpenTofu's two newest releases are 1.12.12 1.13.10")
	tofu("1.12.12", "1.13.9", "1.14.0")
	check("a tofu matrix behind a new minor", "OpenTofu's two newest releases are 1.13.9 1.14.0")
	// Both behind: each is reported, so the first doesn't hide the second.
	terraform("1.16.7", "1.17.1", "1.18.0")
	check("both behind", "OpenTofu's two newest releases are 1.13.9 1.14.0", "Terraform's two newest releases are 1.17.1 1.18.0")
	terraform("1.16.7", "1.17.1")
	tofu("1.12.12", "1.13.9")
	if err := os.WriteFile(ci, []byte("jobs: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	check("a workflow with no matrices", "no terraform: [...] matrix", "no tofu: [...] matrix")
	indexes[0] = []byte("not json")
	check("an index that isn't JSON", "Terraform's release index doesn't parse")
}
