package repocheck

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"
	"golang.org/x/mod/semver"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testutil"
)

// exceptionFile lists the Go module versions in go.mod and Go toolchain
// versions that may be taken up before they're minReleaseAge old, each because
// it fixes a vulnerability this provider's code calls. The file's own comment
// says how to add one.
const (
	exceptionFile   = "ci/security-exceptions.txt"
	toolchainModule = "golang.org/toolchain"
)

// securityException is one line of exceptionFile.
type securityException struct {
	line            int
	module, version string
	// advisory is the Go vulnerability database's ID, GO-YYYY-NNNN, or
	// GitHub's, GHSA-xxxx-xxxx-xxxx.
	advisory string
	approver string
	approved time.Time
	reason   string
}

var (
	advisoryID  = regexp.MustCompile(`^(?:GO-\d{4}-\d{4,}|GHSA(?:-[23456789cfghjmpqrvwx]{4}){3})$`)
	githubLogin = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}$`)
)

// readSecurityExceptions reads exceptionFile's lines, and a problem for each
// line that isn't 'module version advisory approver YYYY-MM-DD reason' and
// each module that has two. A read error returns no entries, so a partial
// file can't be scanned as though it were complete.
func readSecurityExceptions(raw []byte) ([]securityException, []string) {
	var entries []securityException
	var problems []string
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	n := 1
	for ; scanner.Scan(); n++ {
		f := strings.Fields(scanner.Text())
		if len(f) == 0 || strings.HasPrefix(f[0], "#") {
			continue
		}
		bad := func(why string) {
			problems = append(problems, fmt.Sprintf("%s:%d %s. A line is 'module version advisory approver YYYY-MM-DD reason'", exceptionFile, n, why))
		}
		if len(f) < 6 {
			bad("has too few fields")
			continue
		}
		e := securityException{line: n, module: f[0], version: f[1], advisory: f[2], approver: f[3], reason: strings.Join(f[5:], " ")}
		var err error
		switch e.approved, err = time.Parse(time.DateOnly, f[4]); {
		case module.Check(e.module, e.version) != nil:
			bad(fmt.Sprintf("names %s %s, which isn't a Go module version: %v", e.module, e.version, module.Check(e.module, e.version)))
		case !advisoryID.MatchString(e.advisory):
			bad(fmt.Sprintf("names advisory %q, which isn't a GO- or GHSA- ID", e.advisory))
		case !githubLogin.MatchString(e.approver):
			bad(fmt.Sprintf("names approver %q, which isn't a GitHub login", e.approver))
		case err != nil:
			bad(fmt.Sprintf("dates its approval %q, which isn't YYYY-MM-DD", f[4]))
		case !strings.HasSuffix(e.reason, ".") || len(f) < 9:
			bad("gives no reason as a sentence ending in a period")
		case slices.ContainsFunc(entries, func(o securityException) bool {
			return o.module == e.module && (e.module != toolchainModule || o.version == e.version)
		}):
			what := e.module
			if e.module == toolchainModule {
				what += " " + e.version
			}
			bad(fmt.Sprintf("excepts %s a second time", what))
		default:
			entries = append(entries, e)
		}
	}
	if err := scanner.Err(); err != nil {
		problems = append(problems, fmt.Sprintf("%s:%d couldn't be read: %v", exceptionFile, n, err))
		return nil, problems
	}
	return entries, problems
}

// heldModule is the hold, if any, whose Dependabot ignore patterns cover
// the Go module path.
func heldModule(path string, holds []hold) (hold, bool) {
	for _, h := range holds {
		for _, p := range h.ignores["gomod"] {
			if prefix, wild := strings.CutSuffix(p, "*"); path == p || wild && strings.HasPrefix(path, prefix) {
				return h, true
			}
		}
	}
	return hold{}, false
}

// exceptionEntryProblems holds each line to the repository's pins and the
// holds, without the clock or the network: go.mod requires that module at
// that version, or a Go pin names that exact toolchain version, and no hold
// covers a module. A hold wins over an exception.
func exceptionEntryProblems(entries []securityException, files map[string]string, holds []hold) []string {
	f, err := modfile.Parse("go.mod", []byte(files["go.mod"]), nil)
	if err != nil {
		return []string{fmt.Sprintf("go.mod doesn't parse: %v", err)}
	}
	pins, _ := dependencyPins(files)
	var problems []string
	for _, e := range entries {
		if h, held := heldModule(e.module, holds); held {
			problems = append(problems, fmt.Sprintf("%s:%d excepts %s %s, and the %s hold covers %s. A hold wins over an exception. "+
				"internal/repocheck/holds_test.go says how to take up a held vendor's fix by hand. Delete the line",
				exceptionFile, e.line, e.module, e.version, h.vendor, e.module))
		}
		if e.module == toolchainModule {
			if !slices.ContainsFunc(pins, func(p dependencyPin) bool { return p.name == e.module && p.version == e.version }) {
				problems = append(problems, fmt.Sprintf("%s:%d excepts Go toolchain %s, which no Go pin names. Delete the line, or except the pinned version",
					exceptionFile, e.line, e.version))
			}
			continue
		}
		i := slices.IndexFunc(f.Require, func(r *modfile.Require) bool { return r.Mod.Path == e.module })
		switch {
		case i < 0:
			problems = append(problems, fmt.Sprintf("%s:%d excepts %s %s, and go.mod doesn't require %s. Delete the line", exceptionFile, e.line, e.module, e.version, e.module))
		case f.Require[i].Mod.Version != e.version:
			problems = append(problems, fmt.Sprintf("%s:%d excepts %s %s, and go.mod requires %s. Delete the line, or except the version go.mod requires",
				exceptionFile, e.line, e.module, e.version, f.Require[i].Mod.Version))
		}
	}
	return problems
}

// exceptionAgeProblems is each line whose version is minReleaseAge old by
// now, so it needs no exception any more, each approved after now, and each
// approved before its version came out. A release time that can't be read
// is a problem, since a check that can't see the date mustn't pass it.
func exceptionAgeProblems(entries []securityException, released func(path, version string) (time.Time, error), now time.Time) []string {
	var problems []string
	days := int(minReleaseAge.Hours() / 24)
	for _, e := range entries {
		out, err := released(e.module, e.version)
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s:%d excepts %s %s, and its release time couldn't be read: %v", exceptionFile, e.line, e.module, e.version, err))
			continue
		}
		if age := now.Sub(out); age >= minReleaseAge {
			problems = append(problems, fmt.Sprintf("%s:%d excepts %s %s, which came out %s, %d days ago. It's at least %d days old, so it needs no exception. Delete the line",
				exceptionFile, e.line, e.module, e.version, out.UTC().Format(time.RFC3339), int(age.Hours()/24), days))
		}
		if e.approved.After(now) {
			problems = append(problems, fmt.Sprintf("%s:%d is dated %s, after today", exceptionFile, e.line, e.approved.Format(time.DateOnly)))
		}
		if e.approved.Before(out.UTC().Truncate(24 * time.Hour)) {
			problems = append(problems, fmt.Sprintf("%s:%d is dated %s, before %s %s came out on %s", exceptionFile, e.line, e.approved.Format(time.DateOnly), e.module, e.version, out.UTC().Format(time.DateOnly)))
		}
	}
	return problems
}

// osvEntry is the part of an OSV record the exception check reads.
type osvEntry struct {
	ID       string        `json:"id"`
	Aliases  []string      `json:"aliases"`
	Affected []osvAffected `json:"affected"`
}

type osvAffected struct {
	Package struct {
		Name string `json:"name"`
	} `json:"package"`
	Ranges []struct {
		Type   string `json:"type"`
		Events []struct {
			Introduced string `json:"introduced"`
			Fixed      string `json:"fixed"`
		} `json:"events"`
	} `json:"ranges"`
}

// vulnFinding is one govulncheck finding. Its first frame is the vulnerable
// module, package or function. A finding whose first frame names a function
// is one this code calls.
type vulnFinding struct {
	OSV          string `json:"osv"`
	FixedVersion string `json:"fixed_version"`
	Trace        []struct {
		Module   string `json:"module"`
		Version  string `json:"version"`
		Package  string `json:"package"`
		Function string `json:"function"`
	} `json:"trace"`
}

// govulnReport is govulncheck -format json's output: the advisories for every
// module in the build, and the findings, which are only for the versions an
// advisory affects.
type govulnReport struct {
	advisories []osvEntry
	findings   []vulnFinding
}

func readGovulncheck(r io.Reader) (govulnReport, error) {
	var report govulnReport
	dec := json.NewDecoder(r)
	for {
		var msg struct {
			OSV     *osvEntry    `json:"osv"`
			Finding *vulnFinding `json:"finding"`
		}
		err := dec.Decode(&msg)
		if errors.Is(err, io.EOF) {
			return report, nil
		}
		if err != nil {
			return report, fmt.Errorf("govulncheck's JSON doesn't parse: %w", err)
		}
		if msg.OSV != nil {
			report.advisories = append(report.advisories, *msg.OSV)
		}
		if msg.Finding != nil {
			report.findings = append(report.findings, *msg.Finding)
		}
	}
}

// advisory is the report's record whose ID or alias is id.
func (r govulnReport) advisory(id string) (osvEntry, bool) {
	for _, a := range r.advisories {
		if a.ID == id || slices.Contains(a.Aliases, id) {
			return a, true
		}
	}
	return osvEntry{}, false
}

// affects says whether the advisory covers path at version, by its SEMVER
// ranges, whose events go up in order.
func (a osvEntry) affects(path, version string) bool {
	for _, aff := range a.Affected {
		if aff.Package.Name != path {
			continue
		}
		for _, r := range aff.Ranges {
			if r.Type != "SEMVER" {
				continue
			}
			in := false
			for _, ev := range r.Events {
				if ev.Introduced != "" && (ev.Introduced == "0" || semver.Compare(version, "v"+ev.Introduced) >= 0) {
					in = true
				}
				if ev.Fixed != "" && semver.Compare(version, "v"+ev.Fixed) >= 0 {
					in = false
				}
			}
			if in {
				return true
			}
		}
	}
	return false
}

func (a osvEntry) names(path string) bool {
	return slices.ContainsFunc(a.Affected, func(aff osvAffected) bool { return aff.Package.Name == path })
}

// vulnerabilityPackage is the OSV package an exception's module or toolchain
// has. Standard-library advisories call the toolchain's package stdlib.
func (e securityException) vulnerabilityPackage() string {
	if e.module == toolchainModule {
		return "stdlib"
	}
	return e.module
}

// vulnerabilityVersion converts a toolchain module version to the Go version
// its standard-library advisory uses. Module versions need no conversion.
func (e securityException) vulnerabilityVersion(version string) string {
	if e.module != toolchainModule {
		return version
	}
	version = strings.TrimPrefix(version, "v0.0.1-go")
	version = strings.TrimSuffix(version, ".linux-amd64")
	return "v" + version
}

// goVersion is the toolchain name GOTOOLCHAIN accepts, or "" for a module.
func goVersion(version module.Version) string {
	if version.Path != toolchainModule || !strings.HasPrefix(version.Version, "v0.0.1-go") || !strings.HasSuffix(version.Version, ".linux-amd64") {
		return ""
	}
	v := strings.TrimSuffix(strings.TrimPrefix(version.Version, "v0.0.1-go"), ".linux-amd64")
	if !goPatchVersion.MatchString(v) {
		return ""
	}
	return "go" + v
}

// replacedModuleVersion is the version of e.module that go.mod required in
// the parent of the commit that pinned the exception's version. An empty
// version means the parent didn't require the module. goModAt reads go.mod at
// the pinning commit's parent, and is injected so the rule's tests stay
// offline. An uncommitted line has no commit, which the reader treats as a
// change against HEAD.
func replacedModuleVersion(e securityException, files map[string]string, committed func(file string, line int) (lineCommit, error), goModAt func(commit string) (string, error)) (string, error) {
	current, err := modfile.Parse("go.mod", []byte(files["go.mod"]), nil)
	if err != nil {
		return "", fmt.Errorf("go.mod doesn't parse: %w", err)
	}
	i := slices.IndexFunc(current.Require, func(r *modfile.Require) bool { return r.Mod.Path == e.module && r.Mod.Version == e.version })
	if i < 0 {
		return "", fmt.Errorf("go.mod doesn't require %s %s", e.module, e.version)
	}
	if replacesModule(current, e.module) {
		return "", fmt.Errorf("go.mod replaces %s. A replaced module can't take a security exception", e.module)
	}
	at, err := committed("go.mod", current.Require[i].Syntax.Start.Line)
	if err != nil {
		return "", err
	}
	raw, err := goModAt(at.commit)
	if err != nil {
		return "", fmt.Errorf("couldn't read go.mod in the pinning commit's parent: %w", err)
	}
	parent, err := modfile.Parse("go.mod", []byte(raw), nil)
	if err != nil {
		return "", fmt.Errorf("go.mod in the pinning commit's parent doesn't parse: %w", err)
	}
	i = slices.IndexFunc(parent.Require, func(r *modfile.Require) bool { return r.Mod.Path == e.module })
	if i < 0 {
		return "", nil
	}
	if replacesModule(parent, e.module) {
		return "", fmt.Errorf("go.mod in the pinning commit's parent replaces %s. A replaced module can't take a security exception", e.module)
	}
	return parent.Require[i].Mod.Version, nil
}

// replacesModule reports whether f has a replace directive for path, at any
// version.
func replacesModule(f *modfile.File, path string) bool {
	return slices.ContainsFunc(f.Replace, func(r *modfile.Replace) bool { return r.Old.Path == path })
}

// exceptionVulnProblems is why govulncheck doesn't back the line, or nothing
// when it does. current is a scan of this tree, for the advisory's record.
// replaced is the module version the pinning commit replaced, and scan scans
// this tree with the module at another version. A module line is backed when
// the advisory affects replaced and govulncheck reports it as called there,
// and the line's version is one the advisory doesn't affect. A toolchain line
// instead scans the newest published earlier version the advisory affects,
// selected from versions.
func exceptionVulnProblems(e securityException, current govulnReport, replaced string, versions []string, scan func(version string) (govulnReport, error)) (previous string, problems []string) {
	where := fmt.Sprintf("%s:%d excepts %s %s for %s", exceptionFile, e.line, e.module, e.version, e.advisory)
	pkg := e.vulnerabilityPackage()
	a, ok := current.advisory(e.advisory)
	switch {
	case !ok:
		return "", []string{fmt.Sprintf("%s, and govulncheck's database has no %s for any module in this build. Check the ID", where, e.advisory)}
	case !a.names(pkg):
		return "", []string{fmt.Sprintf("%s, and %s isn't about %s", where, a.ID, e.module)}
	case a.affects(pkg, e.vulnerabilityVersion(e.version)):
		return "", []string{fmt.Sprintf("%s, and %s still affects %s, so it doesn't fix it", where, a.ID, e.version)}
	}
	if e.module == toolchainModule {
		for _, f := range current.findings {
			if f.OSV == a.ID && len(f.Trace) > 0 && f.Trace[0].Module == pkg && f.Trace[0].Function != "" {
				return "", []string{fmt.Sprintf("%s, and govulncheck still reports %s as called under %s. Delete the line", where, a.ID, e.version)}
			}
		}
	}
	if e.module == toolchainModule {
		for _, v := range versions {
			if !strings.HasSuffix(v, ".linux-amd64") {
				continue
			}
			if semver.Compare(v, e.version) < 0 && a.affects(pkg, e.vulnerabilityVersion(v)) && semver.Compare(v, previous) > 0 {
				previous = v
			}
		}
		if previous == "" {
			return "", []string{fmt.Sprintf("%s, and no published version of %s before it is one %s affects, so there's nothing it fixes", where, e.module, a.ID)}
		}
	} else {
		previous = replaced
		switch {
		case previous == "":
			return "", []string{fmt.Sprintf("%s, and go.mod in the pinning commit's parent didn't require %s. A module the parent didn't require can't take an exception", where, e.module)}
		case !a.affects(pkg, previous):
			return previous, []string{fmt.Sprintf("%s, and the pinning commit replaced %s, which %s doesn't affect. An update from an already-fixed version can't take an exception", where, previous, a.ID)}
		}
	}
	scanned, err := scan(previous)
	if err != nil {
		return previous, []string{fmt.Sprintf("%s, and govulncheck couldn't scan this code with %s %s: %v", where, e.module, previous, err)}
	}
	reported, called := false, false
	for _, f := range scanned.findings {
		if f.OSV != a.ID || len(f.Trace) == 0 || f.Trace[0].Module != pkg {
			continue
		}
		reported = true
		called = called || f.Trace[0].Function != ""
	}
	switch {
	case !reported:
		return previous, []string{fmt.Sprintf("%s, and govulncheck doesn't report %s with %s at %s, the newest version it affects. Delete the line", where, a.ID, e.module, previous)}
	case !called:
		return previous, []string{fmt.Sprintf("%s, and with %s at %s govulncheck finds %s in the build but this provider's code doesn't call it. "+
			"A vulnerability the code doesn't call fails no check, so its fix waits the week like any update. Delete the line", where, e.module, previous, a.ID)}
	}
	return previous, nil
}

// exceptionVulnProblemsOnTargets requires one release target to prove both
// sides of the exception. Another target's import-only report can't hide a
// reachable call in platform-specific code.
func exceptionVulnProblemsOnTargets(e securityException, current map[string]govulnReport, replaced string, versions []string,
	scan func(version, target string) (govulnReport, error),
) (previous string, problems []string) {
	var allProblems []string
	for _, target := range slices.Sorted(maps.Keys(current)) {
		previous, problems := exceptionVulnProblems(e, current[target], replaced, versions, func(version string) (govulnReport, error) {
			return scan(version, target)
		})
		if len(problems) == 0 {
			return previous, nil
		}
		for _, problem := range problems {
			allProblems = append(allProblems, target+": "+problem)
		}
	}
	if len(allProblems) == 0 {
		return "", []string{"no release targets were scanned for " + e.module + " " + e.version}
	}
	return "", allProblems
}

// youngModuleRefusal is why a Go module or toolchain version, pinned in file
// before it was minReleaseAge old, can't stay, or "" when it can. The
// provider's go.mod takes module exceptions, and every Go pin takes toolchain
// exceptions. The modules under ci/ build CI's tools, and CI's inputs wait the
// week. A version that's still young needs a line in exceptionFile now, which
// make security-exceptions-check holds to the rule. Once it's a week old that
// line is deleted, and atPin, the lines the file had in the commit that pinned
// it, show it was excepted when it was pinned.
func youngModuleRefusal(file string, line int, path, version string, released, pinned, now time.Time, current, atPin []securityException) string {
	age := pinned.Sub(released)
	if age >= minReleaseAge {
		return ""
	}
	excepts := func(entries []securityException) bool {
		return slices.ContainsFunc(entries, func(e securityException) bool { return e.module == path && e.version == version })
	}
	canExcept := file == "go.mod" || path == toolchainModule
	if canExcept && (excepts(current) || now.Sub(released) >= minReleaseAge && excepts(atPin)) {
		return ""
	}
	what := "Go module " + path + " " + version
	if path == toolchainModule {
		what = "Go " + strings.TrimSuffix(strings.TrimPrefix(version, "v0.0.1-go"), ".linux-amd64")
	}
	days := int(minReleaseAge.Hours() / 24)
	msg := fmt.Sprintf("%s:%d takes up %s, which came out %s and was pinned %s, %s later. A version has to be %d days old before it's pinned. Commit it again after %s, or keep the older version",
		file, line, what, released.UTC().Format(time.RFC3339), pinned.UTC().Format(time.RFC3339), age.Round(time.Minute), days, released.Add(minReleaseAge).UTC().Format(time.RFC3339))
	if !canExcept {
		return msg + ". The modules under ci/ build CI's tools, and CI's inputs get no manual security exception."
	}
	return msg + fmt.Sprintf(". If %s fixes a vulnerability this provider's code calls, add a line for it to %s, in the same commit, as that file's comment says: '%s %s ADVISORY APPROVER YYYY-MM-DD reason'",
		version, exceptionFile, path, version)
}

func readRepoFile(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), name))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// The exception file parses, and each line names a version go.mod requires
// that no hold covers. None of this reads the clock or the network, so it
// runs on every pull request.
func TestSecurityExceptionsAreWellFormed(t *testing.T) {
	t.Parallel()
	entries, problems := readSecurityExceptions(readRepoFile(t, exceptionFile))
	problems = append(problems, exceptionEntryProblems(entries, trackedFileTexts(t, repoRoot(t)), holds)...)
	for _, p := range problems {
		t.Error(p)
	}
}

// The rule against govulncheck's own output for golang.org/x/text, recorded
// in testdata/govulncheck: called.json is a scan of code that calls
// language.ParseAcceptLanguage with x/text v0.3.7, which GO-2022-1059
// affects, and imported.json is the same code calling language.Parse, which
// it doesn't. v0.3.8 fixes it.
func TestSecurityExceptionRule(t *testing.T) {
	t.Parallel()
	report := func(name string) govulnReport {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join("testdata", "govulncheck", name))
		if err != nil {
			t.Fatal(err)
		}
		r, err := readGovulncheck(bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	called, imported := report("called.json"), report("imported.json")
	versions := []string{"v0.3.5", "v0.3.6", "v0.3.7", "v0.3.8", "v0.3.9"}
	released := time.Date(2022, 10, 11, 18, 0, 0, 0, time.UTC)
	pinned := released.Add(2 * 24 * time.Hour)
	now := pinned.Add(time.Hour)
	gomod := "module example.com/m\n\ngo 1.26\n\nrequire (\n\tgolang.org/x/text v0.3.8\n\tgithub.com/hashicorp/terraform-plugin-go v0.31.0\n)\n"
	line := "golang.org/x/text v0.3.8 GO-2022-1059 example-approver 2022-10-12 A crafted Accept-Language header stalls the provider's parser.\n"
	entries := func(t *testing.T, text string) []securityException {
		t.Helper()
		e, problems := readSecurityExceptions([]byte(text))
		if len(problems) > 0 {
			t.Fatal(problems)
		}
		return e
	}
	scanWith := func(r govulnReport) func(string) (govulnReport, error) {
		return func(v string) (govulnReport, error) {
			if v != "v0.3.7" {
				return govulnReport{}, fmt.Errorf("scanned at %s, not v0.3.7, the newest version GO-2022-1059 affects", v)
			}
			return r, nil
		}
	}
	releasedAt := func(at time.Time) func(string, string) (time.Time, error) {
		return func(string, string) (time.Time, error) { return at, nil }
	}
	// All of the rule's checks on one tree: the line, go.mod, the clock and
	// govulncheck. want is a problem one of them has to give, or "" for none.
	rule := func(t *testing.T, text, gomod string, scan govulnReport, now time.Time, want string) {
		t.Helper()
		es := entries(t, text)
		var problems []string
		if r := youngModuleRefusal("go.mod", 6, "golang.org/x/text", "v0.3.8", released, pinned, now, es, nil); r != "" {
			problems = append(problems, r)
		}
		problems = append(problems, exceptionEntryProblems(es, map[string]string{"go.mod": gomod}, holds)...)
		problems = append(problems, exceptionAgeProblems(es, releasedAt(released), now)...)
		for _, e := range es {
			_, p := exceptionVulnProblems(e, called, "v0.3.7", versions, scanWith(scan))
			problems = append(problems, p...)
		}
		switch {
		case want == "" && len(problems) > 0:
			t.Fatalf("refused: %q", problems)
		case want != "" && !slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, want) }):
			t.Fatalf("no problem says %q: %q", want, problems)
		}
	}
	t.Run("a young version with a line for a called vulnerability it fixes", func(t *testing.T) {
		rule(t, line, gomod, called, now, "")
	})
	t.Run("the same with a GHSA ID", func(t *testing.T) {
		rule(t, strings.Replace(line, "GO-2022-1059", "GHSA-69ch-w2m2-3vjp", 1), gomod, called, now, "")
	})
	t.Run("an update from an already-fixed version", func(t *testing.T) {
		es := entries(t, line)
		_, problems := exceptionVulnProblems(es[0], called, "v0.3.8", versions, scanWith(called))
		want := "the pinning commit replaced v0.3.8, which GO-2022-1059 doesn't affect"
		if !slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, want) }) {
			t.Fatalf("no problem says %q: %q", want, problems)
		}
	})
	t.Run("a module the pinning commit's parent didn't require", func(t *testing.T) {
		es := entries(t, line)
		_, problems := exceptionVulnProblems(es[0], called, "", versions, scanWith(called))
		want := "go.mod in the pinning commit's parent didn't require golang.org/x/text"
		if !slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, want) }) {
			t.Fatalf("no problem says %q: %q", want, problems)
		}
	})
	t.Run("a young version with no line", func(t *testing.T) {
		rule(t, "", gomod, called, now, "go.mod:6 takes up Go module golang.org/x/text v0.3.8, which came out 2022-10-11T18:00:00Z and was pinned 2022-10-13T18:00:00Z, 48h0m0s later. "+
			"A version has to be 7 days old before it's pinned. Commit it again after 2022-10-18T18:00:00Z, or keep the older version. "+
			"If v0.3.8 fixes a vulnerability this provider's code calls, add a line for it to ci/security-exceptions.txt")
	})
	t.Run("a line for a vulnerability the code doesn't call", func(t *testing.T) {
		rule(t, line, gomod, imported, now, "this provider's code doesn't call it")
	})
	t.Run("a line for a vulnerability govulncheck no longer reports", func(t *testing.T) {
		rule(t, line, gomod, govulnReport{}, now, "govulncheck doesn't report GO-2022-1059 with golang.org/x/text at v0.3.7")
	})
	t.Run("a line for an advisory the version doesn't fix", func(t *testing.T) {
		rule(t, strings.Replace(line, "GO-2022-1059", "GO-2026-5970", 1), gomod, called, now, "GO-2026-5970 still affects v0.3.8, so it doesn't fix it")
	})
	t.Run("a line for an advisory govulncheck doesn't know", func(t *testing.T) {
		rule(t, strings.Replace(line, "GO-2022-1059", "GO-2099-0001", 1), gomod, called, now, "has no GO-2099-0001")
	})
	t.Run("a line whose version is a week old", func(t *testing.T) {
		rule(t, line, gomod, called, released.Add(minReleaseAge), "came out 2022-10-11T18:00:00Z, 7 days ago. It's at least 7 days old, so it needs no exception. Delete the line")
	})
	t.Run("a line for a version go.mod doesn't require", func(t *testing.T) {
		rule(t, line, strings.Replace(gomod, "v0.3.8", "v0.3.9", 1), called, now, "and go.mod requires v0.3.9. Delete the line")
	})
	t.Run("a line dated after today", func(t *testing.T) {
		rule(t, strings.Replace(line, "2022-10-12", "2022-10-20", 1), gomod, called, now, "is dated 2022-10-20, after today")
	})
	t.Run("a line for a held vendor's module", func(t *testing.T) {
		held := "github.com/hashicorp/terraform-plugin-go v0.31.0 GO-2022-1059 example-approver 2022-10-12 A fix the hold has to let through first.\n"
		rule(t, held, gomod, called, now, "excepts github.com/hashicorp/terraform-plugin-go v0.31.0, and the HashiCorp hold covers github.com/hashicorp/terraform-plugin-go. A hold wins over an exception")
	})
	t.Run("a young version under ci/ with a line", func(t *testing.T) {
		r := youngModuleRefusal("ci/gosec/go.mod", 9, "golang.org/x/text", "v0.3.8", released, pinned, now, entries(t, line), nil)
		if !strings.Contains(r, "CI's inputs get no manual security exception") {
			t.Fatalf("not refused as a CI input: %q", r)
		}
	})
	t.Run("a version pinned young, a week old now, excepted when pinned", func(t *testing.T) {
		later := released.Add(30 * 24 * time.Hour)
		if r := youngModuleRefusal("go.mod", 6, "golang.org/x/text", "v0.3.8", released, pinned, later, nil, entries(t, line)); r != "" {
			t.Fatalf("refused: %q", r)
		}
		if r := youngModuleRefusal("go.mod", 6, "golang.org/x/text", "v0.3.8", released, pinned, later, nil, nil); !strings.Contains(r, "48h0m0s later") {
			t.Fatalf("a version pinned young with no line then wasn't refused: %q", r)
		}
		// A line in the pinning commit that's gone now doesn't admit a
		// version that's still young: only a line make
		// security-exceptions-check holds to the rule does.
		if r := youngModuleRefusal("go.mod", 6, "golang.org/x/text", "v0.3.8", released, pinned, now, nil, entries(t, line)); r == "" {
			t.Fatal("a young version was admitted by a line that's gone")
		}
	})
	t.Run("a reachable fix on Windows only", func(t *testing.T) {
		es := entries(t, line)
		current := map[string]govulnReport{"linux/amd64": called, "windows/amd64": called}
		scan := func(version, target string) (govulnReport, error) {
			if version != "v0.3.7" {
				return govulnReport{}, fmt.Errorf("scanned at %s, not v0.3.7", version)
			}
			if target == "windows/amd64" {
				return called, nil
			}
			return imported, nil
		}
		_, problems := exceptionVulnProblemsOnTargets(es[0], current, "v0.3.7", versions, scan)
		if len(problems) > 0 {
			t.Fatalf("the Linux import-only report hid the Windows call: %q", problems)
		}
	})
}

// A standard-library advisory is about stdlib, while the pin is the
// golang.org/toolchain module. The current scan has no finding, and the scan
// under the previous Go reports the advisory as called.
func TestGoToolchainSecurityExceptionRule(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile(filepath.Join("testdata", "govulncheck", "stdlib.json"))
	if err != nil {
		t.Fatal(err)
	}
	previousReport, err := readGovulncheck(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	currentReport := previousReport
	currentReport.findings = nil
	mod, err := toolchainModfile([]byte("module example.com/m\n\ngo 1.26.11\n\ntoolchain go1.26.11\n"), "1.26.10")
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := modfile.Parse("scan.mod", mod, nil)
	if err != nil || parsed.Go.Version != "1.26.10" || parsed.Toolchain != nil {
		t.Fatalf("temporary modfile doesn't select the previous Go: %s, %v", mod, err)
	}
	version := "v0.0.1-go1.26.11.linux-amd64"
	line := toolchainModule + " " + version + " GO-2026-6859 example-approver 2026-12-02 A crafted response makes the provider's HTTP parser loop.\n"
	entries, problems := readSecurityExceptions([]byte(line))
	if len(problems) > 0 {
		t.Fatal(problems)
	}
	files := map[string]string{
		"go.mod":              "module example.com/m\n\ngo 1.26.11\n",
		".go-release-version": "1.26.11\n",
		".github/workflows/ci.yml": "env:\n" +
			"  GO_VERSION: \"1.26.11\"\n",
	}
	problems = exceptionEntryProblems(entries, files, holds)
	released := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	pinned := released.Add(4 * 24 * time.Hour)
	now := pinned.Add(time.Hour)
	pins, pinProblems := dependencyPins(files)
	problems = append(problems, pinProblems...)
	records := []releaseRecord{{kind: "module", name: toolchainModule, version: version, released: released}}
	committed := func(string, int) (lineCommit, error) { return lineCommit{at: pinned, commit: "go-bump"}, nil }
	none := func(string) ([]securityException, error) { return nil, nil }
	problems = append(problems, dependencyAgeProblems(pins, records, committed, now, entries, none, nil)...)
	problems = append(problems, exceptionAgeProblems(entries, func(string, string) (time.Time, error) { return released, nil }, now)...)
	versions := []string{
		"v0.0.1-go1.26.9.linux-amd64",
		"v0.0.1-go1.26.10.linux-amd64",
		"v0.0.1-go1.26.10.darwin-arm64",
		version,
	}
	scan := func(v string) (govulnReport, error) {
		if v != "v0.0.1-go1.26.10.linux-amd64" {
			return govulnReport{}, fmt.Errorf("scanned at %s, not the previous Linux toolchain", v)
		}
		return previousReport, nil
	}
	previous, more := exceptionVulnProblems(entries[0], currentReport, "", versions, scan)
	if previous != "v0.0.1-go1.26.10.linux-amd64" {
		t.Errorf("scanned previous version %q", previous)
	}
	problems = append(problems, more...)
	if len(problems) > 0 {
		t.Fatalf("a toolchain exception for a called standard-library vulnerability was refused: %q", problems)
	}
	if refusal := youngModuleRefusal("go.mod", 3, toolchainModule, version, released, pinned, now, nil, nil); !strings.Contains(refusal, "add a line for it to ci/security-exceptions.txt") {
		t.Fatalf("a young toolchain without an exception wasn't refused: %q", refusal)
	}
	if _, problems := exceptionVulnProblems(entries[0], previousReport, "", versions, scan); !slices.ContainsFunc(problems, func(p string) bool {
		return strings.Contains(p, "still reports GO-2026-6859 as called")
	}) {
		t.Fatalf("a finding under the new toolchain wasn't refused: %q", problems)
	}
}

func TestReplacedModuleVersion(t *testing.T) {
	t.Parallel()
	e := securityException{module: "golang.org/x/text", version: "v0.3.8"}
	files := map[string]string{"go.mod": "module example.com/m\n\ngo 1.26\n\nrequire golang.org/x/text v0.3.8\n"}
	committed := func(file string, line int) (lineCommit, error) {
		if file != "go.mod" || line != 5 {
			return lineCommit{}, fmt.Errorf("blamed %s:%d, not the requirement", file, line)
		}
		return lineCommit{commit: "pin"}, nil
	}
	goModAt := func(commit string) (string, error) {
		if commit != "pin" {
			return "", fmt.Errorf("read the parent of %q, not the pinning commit", commit)
		}
		return "module example.com/m\n\ngo 1.26\n\nrequire golang.org/x/text v0.3.7\n", nil
	}
	replaced, err := replacedModuleVersion(e, files, committed, goModAt)
	if err != nil || replaced != "v0.3.7" {
		t.Fatalf("replaced version is %q, %v, want v0.3.7", replaced, err)
	}
	goModAt = func(string) (string, error) { return "module example.com/m\n\ngo 1.26\n", nil }
	replaced, err = replacedModuleVersion(e, files, committed, goModAt)
	if err != nil || replaced != "" {
		t.Fatalf("a module absent from the parent returned %q, %v, want no version", replaced, err)
	}
	goModAt = func(string) (string, error) {
		return "module example.com/m\n\ngo 1.26\n\nrequire golang.org/x/text v0.3.7\n\nreplace golang.org/x/text => golang.org/x/text v0.3.8\n", nil
	}
	if _, err = replacedModuleVersion(e, files, committed, goModAt); err == nil || !strings.Contains(err.Error(), "parent replaces golang.org/x/text") {
		t.Fatalf("a parent that replaced the module returned %v, want a refusal naming the replace", err)
	}
	replacedNow := map[string]string{"go.mod": files["go.mod"] + "\nreplace golang.org/x/text => golang.org/x/text v0.3.9\n"}
	if _, err = replacedModuleVersion(e, replacedNow, committed, goModAt); err == nil || !strings.Contains(err.Error(), "go.mod replaces golang.org/x/text") {
		t.Fatalf("a current replace returned %v, want a refusal naming the replace", err)
	}
}

func TestSecurityExceptionLinesRefuse(t *testing.T) {
	t.Parallel()
	good := "golang.org/x/text v0.3.8 GO-2022-1059 example-approver 2022-10-12 A crafted header stalls the parser."
	for _, c := range []struct{ name, old, new, want string }{
		{"too few fields", " A crafted header stalls the parser.", "", "has too few fields"},
		{"a version that isn't one", "v0.3.8", "0.3.8", "isn't a Go module version"},
		{"a CVE ID", "GO-2022-1059", "CVE-2022-32149", "isn't a GO- or GHSA- ID"},
		{"an approver that isn't a login", "example-approver", "@example", "isn't a GitHub login"},
		{"a date that isn't one", "2022-10-12", "12/10/2022", "isn't YYYY-MM-DD"},
		{"no sentence", "stalls the parser.", "stalls it", "gives no reason as a sentence"},
		{"a module twice", good, good + "\n" + strings.Replace(good, "v0.3.8", "v0.3.9", 1), "excepts golang.org/x/text a second time"},
	} {
		edited := strings.Replace(good, c.old, c.new, 1)
		if edited == good {
			t.Fatalf("%s: %q isn't in the line, so the case tests nothing", c.name, c.old)
		}
		_, problems := readSecurityExceptions([]byte(edited + "\n"))
		if !slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, c.want) }) {
			t.Errorf("%s: no problem says %q: %q", c.name, c.want, problems)
		}
	}
	if _, problems := readSecurityExceptions([]byte("# a comment\n\n" + good + "\n")); len(problems) > 0 {
		t.Errorf("a good line was refused: %q", problems)
	}
	_, problems := readSecurityExceptions([]byte("# a comment\n" + strings.Repeat("x", 64<<10) + "\n"))
	if !slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, exceptionFile+":2 couldn't be read") }) {
		t.Errorf("a line over 64 KB didn't report its file and line: %q", problems)
	}
	entries, problems := readSecurityExceptions([]byte(good + "\n" + strings.Repeat("x", 64<<10)))
	if len(entries) != 0 {
		t.Errorf("a truncated file returned %d entries from its readable prefix", len(entries))
	}
	if !slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, exceptionFile+":2 couldn't be read") }) {
		t.Errorf("an unterminated line over 64 KB didn't report its file and line: %q", problems)
	}
}

func TestGovulncheckScanCommands(t *testing.T) {
	t.Parallel()
	const bin = "golang.org/x/vuln/cmd/govulncheck@v1.8.0"
	files := map[string]string{
		"go.mod":  "module example.com/m\n\ngo 1.26.11\n\ntoolchain go1.26.11\n\nrequire golang.org/x/text v0.44.0\n",
		"go.sum":  "the original sums\n",
		"main.go": "package main\n",
	}
	original := files["go.mod"]
	dir := t.TempDir()
	at := module.Version{Path: "golang.org/x/text", Version: "v0.3.7"}
	root, err := govulncheckTree(dir, files, at)
	if err != nil {
		t.Fatal(err)
	}
	read := func(root, name string) string {
		t.Helper()
		raw, readErr := os.ReadFile(filepath.Join(root, name))
		if readErr != nil {
			t.Fatal(readErr)
		}
		return string(raw)
	}
	if files["go.mod"] != original {
		t.Fatal("preparing the scan changed the source go.mod")
	}
	if got := read(root, "go.sum"); got != files["go.sum"] {
		t.Fatalf("the scan's go.sum is %q, want the original sums", got)
	}
	if got := read(root, "main.go"); got != files["main.go"] {
		t.Fatalf("the scan's main.go is %q, want the original source", got)
	}
	parsed, err := modfile.Parse("go.mod", []byte(read(root, "go.mod")), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(parsed.Require) != 1 || parsed.Require[0].Mod != at {
		t.Fatalf("the temporary go.mod requires %v, want %v", parsed.Require, at)
	}
	if len(parsed.Replace) != 1 || parsed.Replace[0].New != at {
		t.Fatalf("the temporary go.mod replacements are %v, want a same-path replacement with %v", parsed.Replace, at)
	}

	install, tidy, scan := govulncheckCommands(bin, dir, root, at, vulnerabilityTarget{})
	gobin := filepath.Join(dir, "bin")
	if !slices.Equal(tidy.Args, []string{"go", "mod", "tidy"}) || tidy.Dir != root {
		t.Errorf("tidy command is %q in %q, want go mod tidy in the temporary tree %q, so the earlier version's sums are in its go.sum", tidy.Args, tidy.Dir, root)
	}
	if !slices.Equal(install.Args, []string{"go", "install", bin}) {
		t.Errorf("install command is %q, want go install with the pinned package", install.Args)
	}
	scanner := filepath.Join(gobin, "govulncheck")
	if !slices.Equal(scan.Args, []string{scanner, "-format", "json", "./..."}) {
		t.Errorf("scan command is %q, want the temporarily installed scanner", scan.Args)
	}
	if install.Dir != dir || scan.Dir != root {
		t.Errorf("commands run in %q and %q, want %q and the temporary tree %q", install.Dir, scan.Dir, dir, root)
	}
	env := func(cmd *exec.Cmd, name string) (string, bool) {
		for i := len(cmd.Env) - 1; i >= 0; i-- {
			if value, ok := strings.CutPrefix(cmd.Env[i], name+"="); ok {
				return value, true
			}
		}
		return "", false
	}
	if got, ok := env(install, "GOBIN"); !ok || got != gobin {
		t.Errorf("install GOBIN is %q, %t, want %q and present", got, ok, gobin)
	}
	for name, cmd := range map[string]*exec.Cmd{"install": install, "tidy": tidy, "scan": scan} {
		if got, ok := env(cmd, "GOWORK"); !ok || got != "off" {
			t.Errorf("%s GOWORK is %q, %t, want off and present", name, got, ok)
		}
		if got, ok := env(cmd, "GOFLAGS"); !ok || got != "" {
			t.Errorf("%s GOFLAGS is %q, %t, want empty and present", name, got, ok)
		}
	}

	windows := vulnerabilityTarget{name: "windows/amd64", goos: "windows", goarch: "amd64", packages: "."}
	_, _, scan = govulncheckCommands(bin, dir, root, at, windows)
	if !slices.Equal(scan.Args, []string{scanner, "-format", "json", "."}) {
		t.Errorf("Windows scan command is %q, want only the root release package", scan.Args)
	}
	for name, want := range map[string]string{"CGO_ENABLED": "0", "GOOS": "windows", "GOARCH": "amd64"} {
		if got, ok := env(scan, name); !ok || got != want {
			t.Errorf("Windows scan %s is %q, %t, want %q and present", name, got, ok, want)
		}
	}

	toolchainDir := t.TempDir()
	toolchainAt := module.Version{Path: toolchainModule, Version: "v0.0.1-go1.26.10.linux-amd64"}
	toolchainRoot, err := govulncheckTree(toolchainDir, files, toolchainAt)
	if err != nil {
		t.Fatal(err)
	}
	toolchainMod, err := modfile.Parse("go.mod", []byte(read(toolchainRoot, "go.mod")), nil)
	if err != nil {
		t.Fatal(err)
	}
	if toolchainMod.Go == nil || toolchainMod.Go.Version != "1.26.10" || toolchainMod.Toolchain != nil {
		t.Fatalf("the temporary toolchain go.mod is %s, want Go 1.26.10 and no toolchain line", read(toolchainRoot, "go.mod"))
	}
	install, tidy, scan = govulncheckCommands(bin, toolchainDir, toolchainRoot, toolchainAt, vulnerabilityTarget{})
	for name, cmd := range map[string]*exec.Cmd{"install": install, "tidy": tidy, "scan": scan} {
		if got, ok := env(cmd, "GOTOOLCHAIN"); !ok || got != "go1.26.10" {
			t.Errorf("%s GOTOOLCHAIN is %q, %t, want go1.26.10 and present", name, got, ok)
		}
	}
	if files["go.mod"] != original {
		t.Fatal("preparing the toolchain scan changed the source go.mod")
	}
}

var securityExceptions = flag.String("security-exceptions", "", "make security-exceptions-check: the govulncheck package and version to scan with")

// make security-exceptions-check. It reads the clock, the module proxy's
// release times and version lists, and the vulnerability database, and runs
// govulncheck for the tree and each earlier version.
func TestSecurityExceptionsAreEarned(t *testing.T) {
	if *securityExceptions == "" {
		t.Skip("not run: make security-exceptions-check runs it with -security-exceptions")
	}
	root := repoRoot(t)
	entries, problems := readSecurityExceptions(readRepoFile(t, exceptionFile))
	files := trackedFileTexts(t, root)
	problems = append(problems, exceptionEntryProblems(entries, files, holds)...)
	now := time.Now()
	committed := blameCommits(root, "", now)
	if raw := files[overrideFile]; raw != "" {
		pins, _ := dependencyPins(files)
		released := proxyReleaseTime(getURL)
		cache := map[module.Version]time.Time{}
		overrideReleases := func(name, version string) (time.Time, error) {
			key := module.Version{Path: name, Version: version}
			if at, ok := cache[key]; ok {
				return at, nil
			}
			at, err := released(name, version)
			if err == nil {
				cache[key] = at
			}
			return at, err
		}
		rule := newOverrideRule(root, now, overrideReleases, committed, t.Logf)
		_, more := rule.check(raw, pins)
		problems = append(problems, more...)
	}
	goModAt := func(commit string) (string, error) {
		revision := commit + "^"
		if commit == "" {
			revision = "HEAD"
		}
		show := exec.Command("git", "-C", root, "show", revision+":go.mod")
		show.Env = testutil.GitEnv()
		raw, err := show.Output()
		if err != nil {
			return "", fmt.Errorf("git show %s:go.mod: %w", revision, err)
		}
		return string(raw), nil
	}
	if len(entries) > 0 {
		problems = append(problems, exceptionAgeProblems(entries, proxyReleaseTime(getURL), now)...)
		targets, err := vulnerabilityTargets(files["Makefile"])
		if err != nil {
			t.Fatal(err)
		}
		scanAt := func(at module.Version, targetName string) (govulnReport, error) {
			for _, target := range targets {
				if target.name == targetName {
					return govulncheckScan(t, *securityExceptions, files, at, target)
				}
			}
			return govulnReport{}, fmt.Errorf("unknown vulnerability target %q", targetName)
		}
		current := map[string]govulnReport{}
		for _, target := range targets {
			report, scanErr := scanAt(module.Version{}, target.name)
			if scanErr != nil {
				t.Fatalf("govulncheck %s: %v", target.name, scanErr)
			}
			current[target.name] = report
		}
		for _, e := range entries {
			reports := current
			replaced := ""
			var versions []string
			if e.module == toolchainModule {
				versions, err = moduleVersions(t.TempDir(), e.module)
				if err == nil {
					reports = map[string]govulnReport{}
					for _, target := range targets {
						var report govulnReport
						report, err = scanAt(module.Version{Path: e.module, Version: e.version}, target.name)
						if err != nil {
							break
						}
						reports[target.name] = report
					}
				}
			} else {
				replaced, err = replacedModuleVersion(e, files, committed, goModAt)
			}
			if err != nil {
				problems = append(problems, fmt.Sprintf("%s:%d: %v", exceptionFile, e.line, err))
				continue
			}
			previous, p := exceptionVulnProblemsOnTargets(e, reports, replaced, versions, func(version, target string) (govulnReport, error) {
				return scanAt(module.Version{Path: e.module, Version: version}, target)
			})
			if len(p) == 0 {
				t.Logf("%s:%d: with %s at %s, govulncheck reports %s as called by this code, and %s fixes it", exceptionFile, e.line, e.module, previous, e.advisory, e.version)
			}
			problems = append(problems, p...)
		}
	}
	for _, p := range problems {
		t.Error(p)
	}
	if len(problems) == 0 {
		t.Logf("%d security exceptions, each for a vulnerability this code calls and its version fixes, each under %d days old", len(entries), int(minReleaseAge.Hours()/24))
	}
}

// proxyReleaseTime is when the Go module proxy first had path at version.
func proxyReleaseTime(get fetcher) func(path, version string) (time.Time, error) {
	return func(path, version string) (time.Time, error) {
		escaped, err := module.EscapePath(path)
		if err != nil {
			return time.Time{}, err
		}
		escapedVersion, err := module.EscapeVersion(version)
		if err != nil {
			return time.Time{}, err
		}
		u := "https://proxy.golang.org/" + escaped + "/@v/" + escapedVersion + ".info"
		raw, err := get(u)
		if err != nil {
			return time.Time{}, err
		}
		var info struct{ Time time.Time }
		if err := json.Unmarshal(raw, &info); err != nil || info.Time.IsZero() {
			return time.Time{}, fmt.Errorf("%s has no time: %v", u, err)
		}
		return info.Time, nil
	}
}

// moduleVersions is every version of path the module proxy lists. It runs
// outside any module, so this tree's go.sum doesn't come into it.
func moduleVersions(dir, path string) ([]string, error) {
	cmd := exec.Command("go", "list", "-m", "-versions", "-json", path)
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go list -m -versions %s: %w: %s", path, err, strings.TrimSpace(stderr.String()))
	}
	var m struct{ Versions []string }
	if err := json.Unmarshal(out, &m); err != nil {
		return nil, fmt.Errorf("go list -m -versions %s: %w", path, err)
	}
	return m.Versions, nil
}

// toolchainModfile is go.mod at an earlier Go, without its toolchain line.
// It becomes go.mod in the temporary scan tree, so the older Go doesn't
// refuse the newer version pinned in the real tree.
func toolchainModfile(gomod []byte, version string) ([]byte, error) {
	f, err := modfile.Parse("go.mod", gomod, nil)
	if err != nil || f.Go == nil {
		return nil, fmt.Errorf("go.mod has no go line: %v", err)
	}
	if err := f.AddGoStmt(version); err != nil {
		return nil, err
	}
	f.DropToolchainStmt()
	return modfile.Format(f.Syntax), nil
}

// govulncheckTree copies the tracked tree, including go.sum, into dir. Only
// the copy's go.mod changes: at selects a module version or an earlier Go.
func govulncheckTree(dir string, files map[string]string, at module.Version) (string, error) {
	gomod, ok := files["go.mod"]
	if !ok {
		return "", errors.New("the govulncheck tree has no go.mod")
	}
	if _, ok := files["go.sum"]; !ok {
		return "", errors.New("the govulncheck tree has no go.sum")
	}
	mod := []byte(gomod)
	toolchain := goVersion(at)
	if toolchain != "" {
		var err error
		mod, err = toolchainModfile(mod, strings.TrimPrefix(toolchain, "go"))
		if err != nil {
			return "", err
		}
	} else if at.Path != "" {
		f, err := modfile.Parse("go.mod", mod, nil)
		if err != nil {
			return "", fmt.Errorf("go.mod doesn't parse: %w", err)
		}
		if err := f.AddRequire(at.Path, at.Version); err != nil {
			return "", fmt.Errorf("set %s to %s in the temporary go.mod: %w", at.Path, at.Version, err)
		}
		if err := f.AddReplace(at.Path, "", at.Path, at.Version); err != nil {
			return "", fmt.Errorf("force %s to %s in the temporary go.mod: %w", at.Path, at.Version, err)
		}
		mod = modfile.Format(f.Syntax)
	}
	root := filepath.Join(dir, "tree")
	for name, text := range files {
		if name == "go.mod" {
			text = string(mod)
		}
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return "", fmt.Errorf("make a directory for %s in the govulncheck tree: %w", name, err)
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			return "", fmt.Errorf("copy %s into the govulncheck tree: %w", name, err)
		}
	}
	return root, nil
}

type vulnerabilityTarget struct {
	name, goos, goarch, packages string
}

// vulnerabilityTargets reuses the release platform list and the vulnerability
// gate's package selection. Linux scans every package. Other targets scan the
// root release package and its imports.
func vulnerabilityTargets(makefile string) ([]vulnerabilityTarget, error) {
	platforms, err := makefilePlatforms(makefile)
	if err != nil {
		return nil, err
	}
	targets := make([]vulnerabilityTarget, 0, len(platforms))
	for _, platform := range platforms {
		goos, goarch, ok := strings.Cut(platform, "_")
		if !ok || goos == "" || goarch == "" {
			return nil, fmt.Errorf("release platform %q isn't os_arch", platform)
		}
		packages := "."
		if goos == "linux" {
			packages = "./..."
		}
		targets = append(targets, vulnerabilityTarget{name: goos + "/" + goarch, goos: goos, goarch: goarch, packages: packages})
	}
	return targets, nil
}

// govulncheckCommands builds, but doesn't run, the pinned installation, the
// tidy that records the earlier version's sums in the temporary go.sum, and
// the scan. All run outside the real tree, with no alternate modfile.
func govulncheckCommands(bin, dir, root string, at module.Version, target vulnerabilityTarget) (install, tidy, scan *exec.Cmd) {
	gobin := filepath.Join(dir, "bin")
	install = exec.Command("go", "install", bin)
	install.Dir = dir
	install.Env = append(os.Environ(), "GOBIN="+gobin, "GOWORK=off", "GOFLAGS=")
	tidy = exec.Command("go", "mod", "tidy")
	tidy.Dir = root
	tidy.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=")
	scanner := filepath.Join(gobin, "govulncheck")
	packages := target.packages
	if packages == "" {
		packages = "./..."
	}
	scan = exec.Command(scanner, "-format", "json", packages)
	scan.Dir = root
	scan.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=")
	if target.goos != "" {
		scan.Env = append(scan.Env, "CGO_ENABLED=0", "GOOS="+target.goos, "GOARCH="+target.goarch)
	}
	if toolchain := goVersion(at); toolchain != "" {
		install.Env = append(install.Env, "GOTOOLCHAIN="+toolchain)
		tidy.Env = append(tidy.Env, "GOTOOLCHAIN="+toolchain)
		scan.Env = append(scan.Env, "GOTOOLCHAIN="+toolchain)
	}
	return install, tidy, scan
}

func runGovulncheckCommand(cmd *exec.Cmd, what string) ([]byte, error) {
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err == nil {
		return out, nil
	}
	if detail := strings.TrimSpace(stderr.String()); detail != "" {
		return nil, fmt.Errorf("%s: %w: %s", what, err, detail)
	}
	return nil, fmt.Errorf("%s: %w", what, err)
}

// govulncheckScan installs the pinned govulncheck into a temporary GOBIN and
// scans a temporary tree at the module or toolchain version in at.
func govulncheckScan(t *testing.T, bin string, files map[string]string, at module.Version, target vulnerabilityTarget) (govulnReport, error) {
	t.Helper()
	dir := t.TempDir()
	root, err := govulncheckTree(dir, files, at)
	if err != nil {
		return govulnReport{}, err
	}
	install, tidy, scan := govulncheckCommands(bin, dir, root, at, target)
	if _, err = runGovulncheckCommand(install, "install govulncheck"); err != nil {
		return govulnReport{}, err
	}
	if _, err = runGovulncheckCommand(tidy, "go mod tidy in the temporary tree"); err != nil {
		return govulnReport{}, err
	}
	out, err := runGovulncheckCommand(scan, "govulncheck")
	if err != nil {
		return govulnReport{}, err
	}
	return readGovulncheck(bytes.NewReader(out))
}
