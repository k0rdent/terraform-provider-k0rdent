package repocheck

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// workflowActionProblems refuses seven things in .github/ under root:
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
//  5. A Terraform or OpenTofu installed outside make install-cli, which
//     checks it against ci/pinned-downloads.txt. A caller that loses the
//     verified CLI path, a version outside TESTING.md's supported set, a
//     matrix check name that hides the version, or a job outside the
//     matrix on an older version.
//  6. Third-party Go validation or another action running while the release
//     job holds its secret key. Signature validation uses a public keyring
//     after the secret keyring and its agent are gone.
//  7. A cache in a release run, or a CI cache save outside a push to main.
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
	releaseSigningToolProblems(w, report)
	releaseToolchainProblems(w, report)
	workflowCacheProblems(w, report)
	cliInstallProblems(w, report)
	workflowCLIPathProblems(w, report)
	workflowGHProblems(w, report)
	cliVersionProblems(w, "terraform", report)
	cliVersionProblems(w, "tofu", report)
	return problems
}

// reportFunc adds one problem to a check's list.
type reportFunc func(format string, args ...any)

// workflowFiles is every workflow and action metadata file under root's
// .github, in path order, with its text.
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
			if err == nil && !d.IsDir() {
				workflow := dir == "workflows" && (strings.HasSuffix(path, ".yml") || strings.HasSuffix(path, ".yaml"))
				actionMetadata := dir == "actions" && (d.Name() == "action.yml" || d.Name() == "action.yaml")
				if workflow || actionMetadata {
					w.files = append(w.files, path)
				}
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
		raw, err := os.ReadFile(f)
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
	value = strings.Trim(value, `"'`)
	return strings.HasPrefix(value, "./") || value == releaseCIWorkflow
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
	killsGPGAgent    = regexp.MustCompile(`gpgconf --homedir "\$RUNNER_TEMP/gnupg" --kill`)
	removesKeyring   = regexp.MustCompile(`rm -rf "\$RUNNER_TEMP/gnupg"`)
	removesPassFile  = regexp.MustCompile(`rm -f "\$RUNNER_TEMP/gpg-passphrase"`)
	releaseGoVersion = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)
)

// cleansUpKeyring is a step that always stops gpg-agent and removes the
// keyring, however the job ends.
func stepAlwaysRuns(s workflowStep) bool {
	var steps []struct {
		If yaml.Node `yaml:"if"`
	}
	if err := yaml.Unmarshal([]byte(s.text), &steps); err != nil || len(steps) != 1 {
		return false
	}
	condition := strings.TrimSpace(steps[0].If.Value)
	if strings.HasPrefix(condition, "${{") && strings.HasSuffix(condition, "}}") {
		condition = strings.TrimSpace(condition[3 : len(condition)-2])
	}
	return condition == "always()"
}

func cleansUpKeyring(s workflowStep) bool {
	return stepAlwaysRuns(s) && killsGPGAgent.MatchString(s.text) && removesKeyring.MatchString(s.text)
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
			return stepAlwaysRuns(s) && removesPassFile.MatchString(s.text)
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
}

var (
	goToolBesideKey      = regexp.MustCompile(`(?m)(?:^|[[:space:];|&(])go[[:space:]]+(?:run|build|install|tool)[[:space:]]+[^[:space:]\\]+`)
	releaseToolBesideKey = regexp.MustCompile(`(?m)(?:^|[[:space:];|&(])(?:goreleaser|syft)(?:[[:space:]]|$)`)
)

func releaseSigningToolProblems(w workflowFiles, report reportFunc) {
	dispatch, ok := w.workflow("release-dispatch.yml")
	if !ok {
		return
	}
	const signing = "build-signed-artifacts"
	steps := workflowSteps(dispatch)
	imported := firstStep(steps, signing, func(s workflowStep) bool {
		return strings.Contains(s.text, "name: Import the organization signing key")
	})
	cleanup := firstStep(steps, signing, cleansUpKeyring)
	if imported == 0 || cleanup == 0 {
		return
	}
	for _, s := range steps {
		if s.job != signing || s.line <= imported || s.line >= cleanup {
			continue
		}
		for _, command := range goToolBesideKey.FindAllString(s.text, -1) {
			fields := strings.Fields(command)
			if len(fields) < 3 || fields[2] != "./internal/tools/release/signingkey" ||
				(fields[1] != "run" && fields[1] != "build") {
				report("release-dispatch.yml:%d runs a Go tool beside the secret signing key: %s", s.line, strings.TrimSpace(command))
			}
		}
		if releaseToolBesideKey.MatchString(s.text) {
			report("release-dispatch.yml:%d runs goreleaser or syft directly beside the secret signing key", s.line)
		}
		if usesAnywhere.MatchString(" " + s.text) {
			report("release-dispatch.yml:%d runs an action beside the secret signing key", s.line)
		}
	}
	prepared := firstStep(steps, signing, func(s workflowStep) bool {
		return strings.Contains(s.text, `go build -o "$RUNNER_TEMP/release-check" ./internal/tools/release`)
	})
	validated := firstStep(steps, signing, func(s workflowStep) bool {
		return strings.Contains(s.text, `"$RUNNER_TEMP/release-check" artifacts "$RUNNER_TEMP/approved/dist"`)
	})
	if prepared == 0 || prepared >= imported || validated == 0 {
		report("release-dispatch.yml doesn't validate release artifacts")
		return
	}
	for _, s := range steps {
		if s.line == validated && (validated < cleanup || !strings.Contains(s.text, `GNUPGHOME="$(mktemp -d "$RUNNER_TEMP/gnupg-public.`) || !strings.Contains(s.text, "--import docs/signing-key.asc")) {
			report("release-dispatch.yml:%d must validate signatures with the committed public key in a new mktemp -d keyring after secret keyring cleanup", s.line)
		}
	}
}

// releaseToolchainProblems is rule 4: one release toolchain, and the
// vulnerability gate scans it. A missing file holds no version, which is the
// problem reported.
func releaseToolchainProblems(w workflowFiles, report reportFunc) {
	releaseGo, err := os.ReadFile(filepath.Join(w.root, ".go-release-version"))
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
	setupGo := usesAction("actions/setup-go")
	cacheFalse := keyFalse("cache")
	var taggedToolchain bool
	for _, s := range workflowSteps(dispatch) {
		if s.job == "build-release-artifacts" && strings.Contains(s.text, "id: build") && !taggedToolchain {
			report("release-dispatch.yml:%d builds without a fresh Go installation from the tagged .go-release-version", s.line)
		}
		if !setupGo.MatchString(s.text) {
			continue
		}
		readsPin := readsFile.MatchString(s.text) && !setsVersion.MatchString(s.text)
		if !readsPin {
			report("release-dispatch.yml:%d sets up Go without reading go-version-file: .go-release-version alone", s.line)
		}
		switch s.job {
		case "build-release-artifacts":
			taggedToolchain = readsPin && cacheFalse.MatchString(s.text)
		case "verify-release-artifacts", "build-signed-artifacts":
			// setup-go enables caching by default.
			if !cacheFalse.MatchString(s.text) {
				report("release-dispatch.yml:%d %s sets up Go with a cache. Add cache: false", s.line, s.job)
			}
		}
	}
}

// vulncheckProblems: make vulncheck runs govulncheck under the release Go as
// well as the CI one, and the CI vulncheck job runs make vulncheck.
func vulncheckProblems(w workflowFiles, report reportFunc) {
	makefile, err := os.ReadFile(filepath.Join(w.root, "Makefile"))
	if err != nil {
		report("Makefile can't be read: %v", err)
	}
	if !regexp.MustCompile(`(?m)^RELEASE_GO_VERSION\s*[:?]?=.*\.go-release-version`).Match(makefile) {
		report("Makefile doesn't read RELEASE_GO_VERSION from .go-release-version")
	}
	if !strings.Contains(vulncheckRecipe(string(makefile)),
		`GOTOOLCHAIN=go$(RELEASE_GO_VERSION) go run -exec "$$scan" golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION)`) {
		report("make vulncheck doesn't scan under the release toolchain (GOTOOLCHAIN=go$(RELEASE_GO_VERSION))")
	}
	ci, _ := w.workflow("ci.yml")
	if !regexp.MustCompile(`(?m)run:\s*make vulncheck\s*$`).MatchString(
		sectionAfter(ci, regexp.MustCompile(`^  vulncheck:`), regexp.MustCompile(`^  [A-Za-z0-9_-]+:`))) {
		report("ci.yml's vulncheck job doesn't run make vulncheck")
	}
}

func vulncheckRecipe(makefile string) string {
	recipe := sectionAfter(makefile, regexp.MustCompile(`^vulncheck:`), regexp.MustCompile(`^[^\t]`))
	lines := strings.Split(recipe, "\n")
	executable := lines[:0]
	for _, line := range lines {
		command := strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(line), "@+-"))
		command = shellCommandBeforeComment(command)
		indent := line[:len(line)-len(strings.TrimLeft(line, " \t"))]
		executable = append(executable, indent+command)
	}
	return strings.Join(executable, "\n")
}

func shellCommandBeforeComment(line string) string {
	var single, double, escaped bool
	for i, r := range line {
		if escaped {
			escaped = false
			continue
		}
		if r == '\\' && !single {
			escaped = true
			continue
		}
		if r == '\'' && !double {
			single = !single
			continue
		}
		if r == '"' && !single {
			double = !double
			continue
		}
		if r == '#' && !single && !double && (i == 0 || line[i-1] == ' ' || line[i-1] == '\t') {
			return line[:i]
		}
	}
	return line
}

// directCLIDownload matches a CLI release site used by a workflow step.
var directCLIDownload = regexp.MustCompile(`releases\.hashicorp\.com|get\.opentofu\.org|github\.com/opentofu/opentofu/releases/download`)

const installCLI = "make install-cli"

// setup-terraform and setup-opentofu trust the release's signature. The
// Make target uses the SHA-256 in ci/pinned-downloads.txt.
func cliInstallProblems(w workflowFiles, report reportFunc) {
	for _, f := range w.files {
		for _, s := range workflowSteps(w.text[f]) {
			for _, action := range []string{"hashicorp/setup-terraform", "opentofu/setup-opentofu"} {
				if usesAction(action).MatchString(s.text) {
					report("%s:%d uses %s. Install the CLI with %s, which checks its archive against the pinned SHA-256", w.rel(f), s.line, action, installCLI)
				}
			}
			if m := directCLIDownload.FindString(s.text); m != "" {
				report("%s:%d downloads from %s. Install the CLI with %s, which checks its archive against the pinned SHA-256", w.rel(f), s.line, m, installCLI)
			}
		}
	}
}

// cliVersionProblems checks that the acceptance matrices cover the versions
// in TESTING.md and jobs outside the matrices use the newer release.
func cliVersionProblems(w workflowFiles, name string, report reportFunc) {
	key := strings.ToUpper(name) + "_VERSION"
	var pinned, listed []string
	for _, f := range w.files {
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
		if v := strings.Map(dropQuotesAndSpace, s[m[1]:]); v != "" && !strings.HasPrefix(v, "${{") {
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
	if name == "tofu" && len(listed) < 2 {
		if len(pinned) == 0 && len(listed) == 0 {
			report("the workflows have no OpenTofu acceptance matrix versions, want two adjacent minor lines")
		} else {
			report("the OpenTofu acceptance matrix must include the previous supported minor line")
		}
	}
	versions := slices.Compact(slices.SortedFunc(slices.Values(slices.Concat(pinned, listed)), compareVersions))
	versions = slices.DeleteFunc(versions, func(v string) bool { return v == "" })
	if len(versions) <= 1 {
		if name == "tofu" && len(versions) == 1 {
			report("the workflows keep only OpenTofu %s, and the acceptance matrix must include the previous supported minor line", versions[0])
		}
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

func TestCleanupConditionRequiresExactAlways(t *testing.T) {
	for _, tc := range []struct {
		text string
		want bool
	}{
		{"\n- if: always()", true},
		{"\n- if: ${{ always() }}", true},
		{"\n- if: '${{ always() }}'", true},
		{"\n- if: always() && success()", false},
		{"\n- run: |\n    if: always()", false},
	} {
		if got := stepAlwaysRuns(workflowStep{text: tc.text}); got != tc.want {
			t.Errorf("condition %q = %t, want %t", tc.text, got, tc.want)
		}
	}
}

func TestVulncheckRecipeMatchesOnlyExecutableScans(t *testing.T) {
	const scan = `GOTOOLCHAIN=go$(RELEASE_GO_VERSION) go run -exec "$scan" golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION)`
	for _, tc := range []struct {
		name, recipe string
		want         bool
	}{
		{"executed", "vulncheck:\n\t" + scan, true},
		{"Make at prefix comment", "vulncheck:\n\t@# " + scan, false},
		{"Make combined prefixes comment", "vulncheck:\n\t+@-# " + scan, false},
		{"executed before an inline comment", "vulncheck:\n\t" + scan + " # release scan", true},
		{"scan only after an inline comment", "vulncheck:\n\ttrue # " + scan, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := strings.Contains(vulncheckRecipe(tc.recipe), scan); got != tc.want {
				t.Errorf("scan present = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestMissingTofuMatrixIsRefused(t *testing.T) {
	var problems []string
	report := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	judgeCLIVersions("tofu", nil, nil, report)
	if len(problems) == 0 {
		t.Fatal("zero OpenTofu versions produced no diagnostic")
	}
	problems = nil
	judgeCLIVersions("tofu", []string{"1.12.12", "1.13.0"}, nil, report)
	if len(problems) == 0 {
		t.Fatal("outside-matrix pins substituted for a two-version acceptance matrix")
	}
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
		{"a commit pin with no version comment", []workflowEdit{{"workflows/ci.yml", `(uses: golangci/golangci-lint-action@[0-9a-f]{40})\s+# v[0-9.]+`, "${1}"}}, "golangci/golangci-lint-action@"},
		{"a checkout that keeps its token", []workflowEdit{{"workflows/nightly.yml", `\n\s+persist-credentials: false\n`, "\n"}}, "keeps its credentials"},
		// The release tag validation was the one job allowed to keep its
		// token. It no longer is: its checkout fetches the history it needs
		// up front.
		{"the tag validation's checkout keeps its token", []workflowEdit{{"workflows/release-dispatch.yml", `(ref: main\n\s+fetch-depth: 0)\n\s+persist-credentials: false\n`, "${1}\n"}}, "in job validate-release-tag keeps its credentials"},
		// The setting only in a comment, which YAML ignores.
		{"persist-credentials: false only in a comment", []workflowEdit{{"workflows/nightly.yml", `\n(\s+)persist-credentials: false\n`, "\n${1}fetch-depth: 0  # persist-credentials: false\n"}}, "keeps its credentials"},
		{"a signing job that keeps its keyring", []workflowEdit{{"workflows/release-dispatch.yml", `rm -rf "\$RUNNER_TEMP/gnupg"`, "true"}}, "removes $RUNNER_TEMP/gnupg"},
		{"artifact validation beside the secret key", []workflowEdit{{"workflows/release-dispatch.yml", `(?s)(      - name: Remove the passphrase file\n)(.*?)(      - name: Validate signed release artifacts\n.*?"\$RUNNER_TEMP/release-check" artifacts "\$RUNNER_TEMP/approved/dist"\n)`, "${3}${1}${2}"}}, "must validate signatures with the committed public key in a new mktemp -d keyring after secret keyring cleanup"},
		// The directory removed, with gpg-agent left running and holding the key.
		{"artifact validation in a keyring that may already exist", []workflowEdit{{"workflows/release-dispatch.yml", `GNUPGHOME="\$\(mktemp -d "\$RUNNER_TEMP/gnupg-public\.XXXXXXXX"\)"`, `GNUPGHOME="$$RUNNER_TEMP/gnupg-public"; install -d -m 700 "$$GNUPGHOME"`}}, "must validate signatures with the committed public key in a new mktemp -d keyring after secret keyring cleanup"},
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
		{"a signing check whose cleanup also requires success", []workflowEdit{{"workflows/release-signing-check.yml", `(- name: Remove the signing keyring\n\s+)if: always\(\)`, "${1}if: always() && success()"}}, "check-signing-key has no 'if: always()' step that stops gpg-agent"},
		{"a signing check that keeps the passphrase file", []workflowEdit{{"workflows/release-signing-check.yml", `rm -f "\$RUNNER_TEMP/gpg-passphrase"`, "true"}}, "removes $RUNNER_TEMP/gpg-passphrase"},
		// The signing job restoring a module and build cache another job
		// wrote, both by saying so and by leaving setup-go's default on.
		{"a signing job that restores a cache", []workflowEdit{{"workflows/release-dispatch.yml", `(?s)(  build-signed-artifacts:\n.*?go-version-file: \.go-release-version\n\s+cache:) false`, "${1} true"}}, "sets up Go with a cache"},
		{"a signing job on setup-go's default cache", []workflowEdit{{"workflows/release-dispatch.yml", `(?s)(  build-signed-artifacts:\n.*?go-version-file: \.go-release-version)\n\s+cache: false`, "${1}"}}, "sets up Go with a cache"},
		{"a verify job that restores a cache", []workflowEdit{{"workflows/release-dispatch.yml", `(?s)(  verify-release-artifacts:\n.*?go-version-file: \.go-release-version\n\s+cache:) false`, "${1} true"}}, "verify-release-artifacts sets up Go with a cache"},
		{"a verify job on setup-go's default cache", []workflowEdit{{"workflows/release-dispatch.yml", `(?s)(  verify-release-artifacts:\n.*?go-version-file: \.go-release-version)\n\s+cache: false`, "${1}"}}, "verify-release-artifacts sets up Go with a cache"},
		{"setup-go's cache in full CI", []workflowEdit{{"workflows/ci.yml", `cache: false`, "cache: true"}}, "lets setup-go restore and save a cache in a release run"},
		{"a combined restore and save in CI", []workflowEdit{{"workflows/ci.yml", `uses: actions/cache/restore@`, "uses: actions/cache@"}}, "uses a cache that restores and saves together"},
		{"a restore in reusable CI", []workflowEdit{{"workflows/ci.yml", regexp.QuoteMeta(cacheReadIf), strings.TrimPrefix(cacheReadIf, noReleaseIf)}}, "can restore a cache in the release gate"},
		{"a restore on pushes to release branches", []workflowEdit{{"workflows/ci.yml", regexp.QuoteMeta(cacheReadIf), noReleaseIf + "(github.event_name == 'pull_request' || github.event_name == 'push')"}}, "or on a release branch push"},
		{"a cache save on pull requests", []workflowEdit{{"workflows/ci.yml", regexp.QuoteMeta(cacheWriteIf), cacheReadIf}}, "can save a cache outside a direct push to main"},
		{"a lint cache in the release gate", []workflowEdit{{"workflows/ci.yml", `skip-cache: true`, "skip-cache: false"}}, "lets golangci-lint cache in a release run"},
		// The release toolchain written into a CI job, where it can drift
		// from the file.
		{"a literal release Go version", []workflowEdit{{"workflows/ci.yml", `go-version-file: \.go-release-version`, `go-version: "1.27.2"`}}, `sets go-version to '"1.27.2"'`},
		// A word in place of a number decides the toolchain just as much.
		{"go-version: stable", []workflowEdit{{"workflows/nightly.yml", `go-version: \$\{\{ env.GO_VERSION \}\}`, "go-version: stable"}}, "sets go-version to 'stable'"},
		// The signing job back on its own GO_VERSION.
		{"a release build that doesn't read .go-release-version", []workflowEdit{{"workflows/release-dispatch.yml", `(?s)(  build-release-artifacts:\n.*?)go-version-file: \.go-release-version`, "${1}go-version: $${{ env.GO_VERSION }}"}}, "without reading go-version-file"},
		{"a cached release build toolchain", []workflowEdit{{"workflows/release-dispatch.yml", `(?s)(  build-release-artifacts:\n.*?go-version-file: \.go-release-version\n\s+cache:) false`, "${1} true"}}, "builds without a fresh Go installation"},
		{"a release version file without a version", []workflowEdit{{"../.go-release-version", `(?s).*`, "stable\n"}}, ".go-release-version is missing"},
		// The bug this check exists for: vulncheck under the CI Go alone.
		{"a vulncheck that skips the release toolchain", []workflowEdit{{"../Makefile", `GOTOOLCHAIN=go\$\(RELEASE_GO_VERSION\) (go run -exec )`, "${1}"}}, "doesn't scan under the release toolchain"},
		{"a release scan only in a recipe comment", []workflowEdit{
			{"../Makefile", `(?m)^\t\t(GOTOOLCHAIN=go\$\(RELEASE_GO_VERSION\) go run -exec .*)$`, "\t\t# ${1}"},
			{"../Makefile", `(?m)^\t\t# (GOTOOLCHAIN=go\$\(RELEASE_GO_VERSION\))`, "\t\ttrue\n\t\t# ${1}"},
		}, "doesn't scan under the release toolchain"},
		{"a release Go version not read from its file", []workflowEdit{{"../Makefile", `(?m)^RELEASE_GO_VERSION \?= .*$`, "RELEASE_GO_VERSION ?= 1.27.2"}}, "doesn't read RELEASE_GO_VERSION from .go-release-version"},
		{"a vulncheck job that doesn't run make vulncheck", []workflowEdit{{"workflows/ci.yml", `run: make vulncheck`, "run: go vet ./..."}}, "vulncheck job doesn't run make vulncheck"},
		{"the CLI installer changes later steps' PATH", []workflowEdit{{"../Makefile", `(?m)^(install-cli:[^\n]*\n)`, "${1}\techo changed >> \"$$$$GITHUB_PATH\"\n"}}, "changes PATH for later steps"},
		{"a CLI installed without the Make target", []workflowEdit{{"workflows/nightly.yml", `run: make install-cli`, `run: go run ./internal/tools/repoaudit install-cli terraform "$$TERRAFORM_VERSION"`}}, "must install the CLI with make install-cli"},
		{"a CLI version interpolated into the script", []workflowEdit{{"workflows/ci.yml", `(?s)(TERRAFORM_VERSION: \$\{\{ matrix\.terraform \}\}\n\s+run: make install-cli)`, `${1} TERRAFORM_VERSION=$${{ matrix.terraform }}`}}, "pass the CLI version through env"},
		{"Make recipes losing the checked CLI", []workflowEdit{{"../Makefile", regexp.QuoteMeta(useVerifiedCLI), "# use the default PATH"}}, "Makefile does not use the workflow's verified CLI directory"},
		{"a CLI caller selecting a different installed version", []workflowEdit{{"workflows/ci.yml", `/\.tools/cli/terraform-1\.17\.3`, "/.tools/cli/terraform-1.16.7"}}, "does not select the directory of the CLI it installed"},
		// An unpinned CLI. A run measured against whatever shipped that day
		// can't tell a red nightly from a new CLI.
		{"an install with no version", []workflowEdit{{"workflows/nightly.yml", `\n\s+TERRAFORM_VERSION: "[^"]*"`, ""}}, "doesn't set exactly one of TERRAFORM_VERSION and TOFU_VERSION"},
		{"an OpenTofu install with no version", []workflowEdit{{"workflows/nightly.yml", `\n\s+TOFU_VERSION: "[^"]*"`, ""}}, "doesn't set exactly one of TERRAFORM_VERSION and TOFU_VERSION"},
		{"an install that names both CLIs", []workflowEdit{{"workflows/nightly.yml", `(\n\s+)TOFU_VERSION: "([^"]*)"`, `${1}TOFU_VERSION: "${2}"${1}TERRAFORM_VERSION: "1.17.2"`}}, "doesn't set exactly one of TERRAFORM_VERSION and TOFU_VERSION"},
		{"an install with an empty version", []workflowEdit{{"workflows/nightly.yml", `TOFU_VERSION: "[^"]*"`, `TOFU_VERSION: ""`}}, "doesn't pin TOFU_VERSION"},
		// The setup actions download on the release's own signature, which a
		// leaked key can make for a replaced archive.
		{"setup-terraform", []workflowEdit{{"workflows/ci.yml", `run: make install-cli`, "uses: hashicorp/setup-terraform@dfe3c3f87815947d99a8997f908cb6525fc44e9e  # v4.0.1"}}, "uses hashicorp/setup-terraform. Install the CLI with"},
		{"a download around install-cli", []workflowEdit{{"workflows/nightly.yml", `run: make demo`, "run: curl -fsSLO https://releases.hashicorp.com/terraform/1.17.2/terraform_1.17.2_linux_amd64.zip && make demo"}}, "downloads from releases.hashicorp.com"},
		{"setup-opentofu", []workflowEdit{{"workflows/nightly.yml", `(?s)(tofu.*?)run: make install-cli`, "${1}uses: opentofu/setup-opentofu@a1320f892987e89d278cc92dc5adc984fb93aca4  # v2.0.2"}}, "uses opentofu/setup-opentofu. Install the CLI with"},
		// A range is no pin either.
		{"a TERRAFORM_VERSION range", []workflowEdit{{"workflows/ci.yml", `TERRAFORM_VERSION: "[0-9][^"]*"`, `TERRAFORM_VERSION: "~1.16"`}}, "doesn't pin TERRAFORM_VERSION"},
		{"a terraform matrix range", []workflowEdit{{"workflows/ci.yml", `terraform: \["1\.16\.\d+"`, `terraform: ["1.16.*"`}}, `lists terraform "1.16.*"`},
		// Two versions under one check name measure two things and report one.
		{"a matrix check name without its version", []workflowEdit{{"workflows/ci.yml", `(?m)^(    name: [^\n]*acceptance under Terraform) \$\{\{ matrix\.terraform \}\}( \(shard [^\n]+)$`, "${1}${2}"}}, "doesn't show"},
		// The newest two stay adjacent. One older Terraform line can stay
		// pinned, and this repository's own matrix proves that case passes.
		{"four terraform versions", []workflowEdit{{"workflows/ci.yml", `terraform: \["1\.16\.\d+",`, `terraform: ["1.14.9", "1.16.7",`}}, "TESTING.md allows two current releases and one pinned Terraform release"},
		{"terraform versions two minors apart", []workflowEdit{{"workflows/ci.yml", `terraform: \["1\.16\.\d+"`, `terraform: ["1.15.9"`}}, "aren't two adjacent minor releases"},
		{"two patches of one minor", []workflowEdit{{"workflows/ci.yml", `terraform: \["1\.16\.\d+"`, `terraform: ["1.17.0"`}}, "aren't two adjacent minor releases"},
		// A job outside the matrix on the older release tests what the
		// matrix already covers and skips the newer one.
		{"a job outside the matrix on the older release", []workflowEdit{{"workflows/nightly.yml", `TERRAFORM_VERSION: "[^"]*"`, `TERRAFORM_VERSION: "1.16.7"`}}, "not the newer release"},
		// OpenTofu follows the same rule, with its own matrix.
		{"a tofu matrix range", []workflowEdit{{"workflows/ci.yml", `tofu: \["1\.12\.\d+"`, `tofu: ["1.12.*"`}}, `lists tofu "1.12.*"`},
		{"a tofu matrix check name without its version", []workflowEdit{{"workflows/ci.yml", `(?m)^(    name: [^\n]*acceptance under OpenTofu) \$\{\{ matrix\.tofu \}\}( \(shard [^\n]+)$`, "${1}${2}"}}, "doesn't show ${{ matrix.tofu }}"},
		{"an older tofu line dropped", []workflowEdit{{"workflows/ci.yml", `tofu: \["1\.12\.\d+", `, `tofu: [`}}, "acceptance matrix must include the previous supported minor line"},
		{"three tofu versions", []workflowEdit{{"workflows/ci.yml", `tofu: \["1\.12\.\d+",`, `tofu: ["1.11.6", "1.12.12",`}}, "pin 3 tofu versions"},
		{"tofu versions two minors apart", []workflowEdit{{"workflows/ci.yml", `tofu: \["1\.12\.\d+"`, `tofu: ["1.11.6"`}}, "pin tofu 1.11.6 and "},
		{"a tofu job outside the matrix on the older release", []workflowEdit{{"workflows/nightly.yml", `TOFU_VERSION: "[^"]*"`, `TOFU_VERSION: "1.12.12"`}}, "pins tofu 1.12.12, not the newer release"},
		// gh reads the checkout it runs in, and these scripts can leave it.
		{"a draft upload that can't tell its repository", []workflowEdit{{"workflows/release-dispatch.yml", `(?s)(- name: Upload the validated files to a draft\n.*?)          GH_REPO: [^\n]*\n`, "${1}"}}, `step "Upload the validated files to a draft" runs gh release without GH_REPO`},
		{"a gh issue call on another repository", []workflowEdit{{"workflows/nightly.yml", `(?s)(nightly-failing issue\n.*?GH_REPO: )[^\n]*`, "${1}example/other"}}, "runs gh issue without GH_REPO"},
		{"a gh api call that fills in the repository", []workflowEdit{{"workflows/release-dispatch.yml", `gh api "repos/\$GITHUB_REPOSITORY/actions/artifacts`, `gh api "repos/{owner}/{repo}/actions/artifacts`}}, "runs gh api without GH_REPO"},
		{"a new gh call inside a checkout", []workflowEdit{{"workflows/ci.yml", `run: make vulncheck`, "run: make vulncheck && gh pr view 1"}}, "runs gh pr without GH_REPO"},
		{"no workflows at all", []workflowEdit{{"workflows", "", ""}, {"actions", "", ""}}, "no workflow files under"},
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
		raw, err := os.ReadFile(filepath.Join(root, f))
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
	raw, err := os.ReadFile(path)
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
