package repocheck

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"maps"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
	"golang.org/x/mod/modfile"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testutil"
)

// make dependency-age-check dates each Go module, action and version-pinned
// tool from its authoritative source when it runs. The downloads in
// ci/pinned-downloads.txt have their own times and make pin-age-check.

// dependencyPin is one place a third-party version is pinned.
type dependencyPin struct {
	file string
	line int
	// kind is how the version is dated: "module" by the Go module proxy,
	// "action" by GitHub's records of the commit and its release, "release"
	// by a GitHub release, and "rust" by Rust's channel manifest.
	kind string
	// name is a module path, or for a Go tool installed by package path, the
	// package path, dated by the module that holds it. For an action or a
	// release it's owner/repo.
	name    string
	version string
	// tag is the release an action's commit pin says it is, from its
	// "# vX.Y.Z" comment.
	tag  string
	pkg  bool
	what string
	// slot identifies the same Go pin in the preceding revision. A
	// replacement or a pin outside the override policy has no slot.
	slot string
}

// goToolchainPin is Go at version v, which the proxy has as the
// golang.org/toolchain module that GOTOOLCHAIN downloads.
func goToolchainPin(file string, line int, v, slot string) dependencyPin {
	return dependencyPin{file: file, line: line, kind: "module", name: toolchainModule, version: "v0.0.1-go" + v + ".linux-amd64", what: "Go " + v, slot: slot}
}

var (
	usesPin                = regexp.MustCompile(`^([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+)(/[^@\s]*)?@([0-9a-f]{40})$`)
	goVersionEnv           = regexp.MustCompile(`^([0-9]+\.[0-9]+(?:\.[0-9]+)?)$`)
	goPatchVersion         = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)
	withVersion            = regexp.MustCompile(`^(v[0-9]+\.[0-9]+\.[0-9]+)$`)
	makeToolVar            = regexp.MustCompile(`^([A-Z0-9_]+_VERSION)\s*\?=\s*(v[0-9]\S*)\s*$`)
	makeUnsupportedToolVar = regexp.MustCompile(`^([A-Z0-9_]+_VERSION)\s*(:=|=)`)
	dockerFrom             = regexp.MustCompile(`(?i)^\s*FROM(?:\s|$)`)
	makeToolUsage          = regexp.MustCompile(`([A-Za-z0-9./_-]+)@\$\(([A-Z0-9_]+_VERSION)\)`)
	makeToolLiteral        = regexp.MustCompile(`\bgo\s+(?:install|run)\s+([A-Za-z0-9./_-]+)@(v[0-9][A-Za-z0-9.+-]*)`)
	rustChannel            = regexp.MustCompile(`^\s*channel\s*=\s*["']([0-9]+\.[0-9]+\.[0-9]+)["']\s*(?:#.*)?$`)
	rustDate               = regexp.MustCompile(`(?m)^date\s*=\s*"([^"]+)"\s*$`)
)

// dependencyPins is every third-party version the files pin: each
// requirement and versioned replacement in go.mod and in the CI tools'
// go.mod files under ci/, each action a workflow or local action pins by
// commit, each Go tool the Makefile pins by variable or literal version,
// golangci-lint's version in a workflow, Rust's channel, and each Go version.
// A pin it can't date is a problem, not skipped.
func dependencyPins(files map[string]string) ([]dependencyPin, []string) {
	var pins []dependencyPin
	var problems []string
	for _, name := range slices.Sorted(maps.Keys(files)) {
		text := files[name]
		base := filepath.Base(name)
		switch {
		case base == "Dockerfile" || base == "Containerfile":
			for n, line := range strings.Split(text, "\n") {
				if dockerFrom.MatchString(line) {
					problems = append(problems, fmt.Sprintf("%s:%d has a FROM line, whose base this check can't date. Use a pin shape this check reads", name, n+1))
				}
			}
			continue
		case (base == "action.yml" || base == "action.yaml") && !strings.HasPrefix(name, ".github/actions/") && !strings.HasPrefix(name, ".github/workflows/"):
			problems = append(problems, fmt.Sprintf("%s:1 is an action outside .github/actions/, whose pins this check can't read. Move it under .github/actions/ or use a pin shape this check reads", name))
			continue
		}
		switch {
		case name == "go.mod" || strings.HasPrefix(name, "ci/") && filepath.Base(name) == "go.mod":
			f, err := modfile.Parse(name, []byte(text), nil)
			if err != nil {
				problems = append(problems, fmt.Sprintf("%s doesn't parse: %v", name, err))
				continue
			}
			for _, r := range f.Require {
				slot := "require"
				if replacesModule(f, r.Mod.Path) {
					slot = ""
				}
				pins = append(pins, dependencyPin{file: name, line: r.Syntax.Start.Line, kind: "module", name: r.Mod.Path, version: r.Mod.Version,
					what: fmt.Sprintf("Go module %s %s", r.Mod.Path, r.Mod.Version), slot: slot})
			}
			for _, r := range f.Replace {
				if r.New.Version == "" {
					continue
				}
				pins = append(pins, dependencyPin{file: name, line: r.Syntax.Start.Line, kind: "module", name: r.New.Path, version: r.New.Version,
					what: fmt.Sprintf("Go replacement %s %s", r.New.Path, r.New.Version)})
			}
			if f.Go != nil && goPatchVersion.MatchString(f.Go.Version) {
				pins = append(pins, goToolchainPin(name, f.Go.Syntax.Start.Line, f.Go.Version, "go"))
			}
			if f.Toolchain != nil {
				pins = append(pins, goToolchainPin(name, f.Toolchain.Syntax.Start.Line, strings.TrimPrefix(f.Toolchain.Name, "go"), "toolchain"))
			}
		case name == ".go-release-version":
			pins = append(pins, goToolchainPin(name, 1, strings.TrimSpace(text), "release"))
		case name == "Makefile":
			usage := map[string]string{}
			for _, m := range makeToolUsage.FindAllStringSubmatch(text, -1) {
				usage[m[2]] = m[1]
			}
			for n, line := range strings.Split(text, "\n") {
				if m := makeUnsupportedToolVar.FindStringSubmatch(line); m != nil {
					problems = append(problems, fmt.Sprintf("Makefile:%d assigns %s with %s, but this check reads only ?= assignments", n+1, m[1], m[2]))
					continue
				}
				for _, m := range makeToolLiteral.FindAllStringSubmatch(line, -1) {
					pins = append(pins, dependencyPin{file: name, line: n + 1, kind: "module", name: m[1], version: m[2], pkg: true,
						what: fmt.Sprintf("%s %s (literal Makefile pin)", m[1], m[2])})
				}
				m := makeToolVar.FindStringSubmatch(line)
				if m == nil {
					continue
				}
				pkg, ok := usage[m[1]]
				if !ok {
					problems = append(problems, fmt.Sprintf("Makefile:%d pins %s, which nothing installs as package@$(%s), so its release can't be dated", n+1, m[1], m[1]))
					continue
				}
				pins = append(pins, dependencyPin{file: name, line: n + 1, kind: "module", name: pkg, version: m[2], pkg: true, what: fmt.Sprintf("%s %s (%s)", pkg, m[2], m[1])})
			}
		case name == "ci/zizmor/rust-toolchain.toml":
			found := false
			for n, line := range strings.Split(text, "\n") {
				if m := rustChannel.FindStringSubmatch(line); m != nil {
					found = true
					pins = append(pins, dependencyPin{file: name, line: n + 1, kind: "rust", name: "rust", version: m[1], what: "Rust " + m[1]})
				}
			}
			if !found {
				problems = append(problems, fmt.Sprintf("%s has no exact Rust channel this check can date", name))
			}
		case strings.HasPrefix(name, ".github/workflows/") || strings.HasPrefix(name, ".github/actions/"):
			if !strings.HasSuffix(name, ".yml") && !strings.HasSuffix(name, ".yaml") {
				continue
			}
			pins, problems = workflowPins(name, text, pins, problems)
		}
	}
	return pins, problems
}

func workflowPins(name, text string, pins []dependencyPin, problems []string) ([]dependencyPin, []string) {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(text), &doc); err != nil {
		return pins, append(problems, fmt.Sprintf("%s doesn't parse as YAML: %v", name, err))
	}
	var walk func(*yaml.Node, bool)
	walk = func(node *yaml.Node, golangciWith bool) {
		if node.Kind != yaml.MappingNode {
			for _, child := range node.Content {
				walk(child, golangciWith)
			}
			return
		}
		uses := ""
		for i := 0; i+1 < len(node.Content); i += 2 {
			if node.Content[i].Value == "uses" {
				uses = node.Content[i+1].Value
			}
		}
		for i := 0; i+1 < len(node.Content); i += 2 {
			key, value := node.Content[i], node.Content[i+1]
			switch {
			case key.Value == "uses":
				if m := usesPin.FindStringSubmatch(value.Value); m != nil {
					tag := ""
					if fields := strings.Fields(strings.TrimSpace(strings.TrimPrefix(value.LineComment, "#"))); len(fields) > 0 {
						tag = fields[0]
					}
					pins = append(pins, dependencyPin{file: name, line: value.Line, kind: "action", name: m[1], version: m[3], tag: tag,
						what: fmt.Sprintf("action %s%s@%s %s", m[1], m[2], m[3][:12], tag)})
				}
			case key.Value == "GO_VERSION" && goVersionEnv.MatchString(value.Value):
				pins = append(pins, goToolchainPin(name, value.Line, value.Value, "GO_VERSION"))
			case key.Value == "version" && withVersion.MatchString(value.Value):
				if !golangciWith {
					problems = append(problems, fmt.Sprintf("%s:%d pins a tool at %s, and only golangci-lint's version: is known, so its release can't be dated", name, value.Line, value.Value))
					continue
				}
				pins = append(pins, dependencyPin{file: name, line: value.Line, kind: "release", name: "golangci/golangci-lint", version: value.Value, what: "golangci-lint " + value.Value})
			}
			walk(value, key.Value == "with" && strings.HasPrefix(uses, "golangci/golangci-lint-action@"))
		}
	}
	walk(&doc, false)
	return pins, problems
}

// releaseRecord is a pinned version's release time from its source.
type releaseRecord struct {
	kind, name, version string
	tag                 string
	released            time.Time
}

func (r releaseRecord) String() string {
	return fmt.Sprintf("%s %s %s %s released %s", r.kind, r.name, r.version, r.tag, r.released.UTC().Format(time.RFC3339Nano))
}

// record is the release record that dates the pin: the same kind, name and
// version, or for a tool pinned by package path, the record of the longest
// module path that holds the package.
func (p dependencyPin) record(records []releaseRecord) (releaseRecord, bool) {
	best, found := releaseRecord{}, false
	kind := p.kind
	if p.pkg {
		kind = "tool"
	}
	for _, r := range records {
		if r.kind != kind || r.version != p.version || r.tag != p.tag {
			continue
		}
		if r.name == p.name || p.pkg && strings.HasPrefix(p.name, r.name+"/") && len(r.name) > len(best.name) {
			best, found = r, true
		}
	}
	return best, found
}

// earlyDependencyAdoptions are the versions pinned less than minReleaseAge
// after they came out, before this check. Each is well over a week old now.
// A new entry here needs a reason as good. An entry nothing pins any more
// fails TestDependencyPinsAreKnown, so the bump that moves past it deletes it.
var earlyDependencyAdoptions = map[string]string{
	"go.mod github.com/getkin/kin-openapi v0.152.0": "pinned 2026-10-23, a day after its release, to clear a security scan's finding, before this check",
	"go.mod github.com/oapi-codegen/runtime v1.8.0": "pinned 2026-10-29, six days after its release, before this check",
}

// earlyAdoptionKey is how earlyDependencyAdoptions names the pin.
func (p dependencyPin) earlyAdoptionKey() string {
	return p.file + " " + p.name + " " + p.version
}

// staleEarlyAdoptions is each earlyDependencyAdoptions entry that no pin
// names any more.
func staleEarlyAdoptions(pins []dependencyPin) []string {
	return staleEarlyAdoptionsFrom(pins, earlyDependencyAdoptions)
}

func staleEarlyAdoptionsFrom(pins []dependencyPin, early map[string]string) []string {
	pinned := map[string]bool{}
	for _, p := range pins {
		pinned[p.earlyAdoptionKey()] = true
	}
	var problems []string
	for _, key := range slices.Sorted(maps.Keys(early)) {
		if !pinned[key] {
			problems = append(problems, fmt.Sprintf("earlyDependencyAdoptions lists %s, which nothing pins any more. Delete the entry", key))
		}
	}
	return problems
}

// lineCommit is when a line was last committed, and in which commit. An
// uncommitted line has no commit.
type lineCommit struct {
	at     time.Time
	commit string
}

// dependencyAgeProblems is each pin committed less than minReleaseAge after
// its version came out, and each committed after now. A version's earliest
// pin is the one judged. A Go module in go.mod may be younger when
// youngModuleRefusal admits it, by an exception now or one in the commit
// that pinned it, which exceptionsAt reads. An explicit override can also
// cover a Go pin in the root, a workflow, or a CI module.
func dependencyAgeProblems(pins []dependencyPin, records []releaseRecord, committed func(file string, line int) (lineCommit, error), now time.Time,
	exceptions []securityException, exceptionsAt func(commit string) ([]securityException, error),
	override func(dependencyPin, lineCommit, time.Time) (bool, error),
) []string {
	return dependencyAgeProblemsWithEarlyAdoptions(pins, records, committed, now, exceptions, exceptionsAt, override, earlyDependencyAdoptions)
}

func dependencyAgeProblemsWithEarlyAdoptions(pins []dependencyPin, records []releaseRecord, committed func(file string, line int) (lineCommit, error), now time.Time,
	exceptions []securityException, exceptionsAt func(commit string) ([]securityException, error),
	override func(dependencyPin, lineCommit, time.Time) (bool, error), early map[string]string,
) []string {
	var problems []string
	type group struct {
		pin   dependencyPin
		first lineCommit
	}
	groups := map[string]*group{}
	var order []string
	for _, p := range pins {
		at, err := committed(p.file, p.line)
		if err != nil {
			problems = append(problems, err.Error())
			continue
		}
		if at.at.After(now.Add(clockSkew)) {
			problems = append(problems, fmt.Sprintf("%s:%d, %s, was committed %s, after this run's time, %s. A commit dated in the future can't show how old a version was when it was pinned. Commit it again with the real date",
				p.file, p.line, p.what, at.at.Format(time.RFC3339), now.UTC().Format(time.RFC3339)))
		}
		key := strings.Join([]string{p.file, p.kind, p.name, p.version, p.tag}, " ")
		g, ok := groups[key]
		if !ok {
			g = &group{pin: p, first: at}
			groups[key] = g
			order = append(order, key)
		}
		if at.at.Before(g.first.at) {
			g.pin, g.first = p, at
		}
	}
	days := int(minReleaseAge.Hours() / 24)
	for _, key := range order {
		g := groups[key]
		p := g.pin
		r, ok := p.record(records)
		if !ok {
			continue
		}
		if h := dependencyReleaseHold(p, r); h != nil {
			problems = append(problems, fmt.Sprintf("%s:%d takes up %s, released %s, which the %s hold covers from %s. Keep a release from before the hold or lift it in internal/repocheck/holds_test.go",
				p.file, p.line, p.what, r.released.UTC().Format(time.RFC3339), h.vendor, h.since.Format(time.DateOnly)))
			continue
		}
		if g.first.at.Sub(r.released) >= minReleaseAge {
			continue
		}
		if _, ok := early[p.earlyAdoptionKey()]; ok {
			continue
		}
		// An override that fails grants nothing. It doesn't cancel a security
		// exception, which admits the pin as if no override existed.
		var overrideProblems []string
		if override != nil && p.slot != "" && !g.first.at.Before(r.released) && !g.first.at.After(now.Add(clockSkew)) {
			allowed, err := override(p, g.first, r.released.Add(minReleaseAge))
			if err != nil {
				overrideProblems = []string{err.Error()}
			} else if allowed {
				continue
			}
		}
		moduleException := p.name != toolchainModule && filepath.Base(p.file) == "go.mod"
		if p.kind == "module" && !p.pkg && (moduleException || p.name == toolchainModule) {
			atPin, err := exceptionsAt(g.first.commit)
			if err != nil {
				problems = append(append(problems, overrideProblems...), err.Error())
				continue
			}
			if refusal := youngModuleRefusal(p.file, p.line, p.name, p.version, r.released, g.first.at, now, exceptions, atPin); refusal != "" {
				if p.slot != "" {
					refusal = strings.TrimSuffix(refusal, ".") + ". For an explicit override, see " + overrideFile + " for the format: file module version expiry advisory required reason."
				}
				problems = append(append(problems, overrideProblems...), refusal)
			}
			continue
		}
		problems = append(problems, overrideProblems...)
		problems = append(problems, fmt.Sprintf("%s:%d takes up %s, which came out %s and was pinned %s, %s later. A version has to be %d days old before it's pinned. Commit it again after %s, or keep the older version. "+
			"Only a Go module in go.mod can take a security exception",
			p.file, p.line, p.what, r.released.UTC().Format(time.RFC3339), g.first.at.UTC().Format(time.RFC3339), g.first.at.Sub(r.released).Round(time.Minute), days,
			r.released.Add(minReleaseAge).UTC().Format(time.RFC3339)))
	}
	return problems
}

func dependencyReleaseHold(p dependencyPin, r releaseRecord) *hold {
	ecosystem := map[string]string{"module": "gomod", "action": "github-actions"}[p.kind]
	if ecosystem == "" {
		return nil
	}
	for i := range holds {
		for _, pattern := range holds[i].ignores[ecosystem] {
			for _, name := range []string{p.name, r.name} {
				if dependencyHoldPatternMatches(pattern, name) && !r.released.Before(holds[i].since) {
					return &holds[i]
				}
			}
		}
	}
	return nil
}

func dependencyHoldPatternMatches(pattern, name string) bool {
	if prefix, ok := strings.CutSuffix(pattern, "/*"); ok {
		return strings.HasPrefix(name, prefix+"/")
	}
	matched, err := path.Match(pattern, name)
	return err == nil && matched
}

// fetchedReleaseTime looks a Go module version up in the records fetched
// from their sources.
func fetchedReleaseTime(records []releaseRecord) func(path, version string) (time.Time, error) {
	return func(path, version string) (time.Time, error) {
		if r, ok := (dependencyPin{kind: "module", name: path, version: version}).record(records); ok {
			return r.released, nil
		}
		return time.Time{}, fmt.Errorf("no release time was fetched for %s %s", path, version)
	}
}

func dependencyPinListed(pins []dependencyPin, file, kind, name, version string) bool {
	return slices.ContainsFunc(pins, func(p dependencyPin) bool {
		return p.file == file && p.kind == kind && p.name == name && p.version == version
	})
}

// The supported pin shapes include YAML keys and values in quotes, versioned
// replacements, literal Makefile tool versions, and Rust's channel.
func TestDependencyPinShapes(t *testing.T) {
	t.Parallel()
	sha := strings.Repeat("a", 40)
	files := map[string]string{
		"go.mod":                           "module example.com/m\n\ngo 1.26\n\nreplace golang.org/x/text => golang.org/x/text v0.3.8\n",
		"Makefile":                         "install:\n\tgo install example.com/tool/cmd/tool@v1.2.3\n\tgo run example.com/other/cmd@v2.0.0\n",
		".github/actions/check/action.yml": "steps:\n  - \"uses\": \"example/action@" + sha + "\"  # v1.2.3\n",
		"ci/zizmor/rust-toolchain.toml":    "[toolchain]\nchannel = \"1.97.0\"\n",
	}
	pins, problems := dependencyPins(files)
	if len(problems) > 0 {
		t.Fatal(problems)
	}
	for _, want := range []struct{ file, kind, name, version string }{
		{"go.mod", "module", "golang.org/x/text", "v0.3.8"},
		{"Makefile", "module", "example.com/tool/cmd/tool", "v1.2.3"},
		{"Makefile", "module", "example.com/other/cmd", "v2.0.0"},
		{".github/actions/check/action.yml", "action", "example/action", sha},
		{"ci/zizmor/rust-toolchain.toml", "rust", "rust", "1.97.0"},
	} {
		if !dependencyPinListed(pins, want.file, want.kind, want.name, want.version) {
			t.Errorf("no %s pin for %s %s in %s: %v", want.kind, want.name, want.version, want.file, pins)
		}
	}
	for _, p := range pins {
		if p.kind == "action" && p.tag != "v1.2.3" {
			t.Errorf("action tag is %q, want v1.2.3", p.tag)
		}
	}
}

// Cross-check the real tree independently of dependencyPins' YAML walk. Any
// supported pin the inventory missed is a failure, not a silent exemption.
func TestTrackedDependencyPinShapesAreClassified(t *testing.T) {
	t.Parallel()
	files := trackedFileTexts(t, repoRoot(t))
	pins, problems := dependencyPins(files)
	for _, p := range problems {
		t.Error(p)
	}
	requireProblem := func(file string, line int, shape string) {
		t.Helper()
		where := fmt.Sprintf("%s:%d", file, line)
		if !slices.ContainsFunc(problems, func(p string) bool { return strings.HasPrefix(p, where) && strings.Contains(p, shape) }) {
			t.Errorf("%s has an unread %s, but the inventory didn't refuse it: %q", where, shape, problems)
		}
	}
	require := func(file, kind, name, version string) {
		t.Helper()
		if !dependencyPinListed(pins, file, kind, name, version) {
			t.Errorf("%s has an unclassified %s pin for %s %s", file, kind, name, version)
		}
	}
	// These detectors deliberately don't share dependencyPins' file filters or
	// assignment expressions. A new tracked shape must be classified or refused.
	walkDockerFrom := regexp.MustCompile(`(?i)^\s*FROM(?:\s|$)`)
	walkMakeAssignment := regexp.MustCompile(`^([A-Z0-9_]+_VERSION)\s*(\?=|:=|=)`)
	for name, text := range files {
		base := filepath.Base(name)
		if base == "Dockerfile" || base == "Containerfile" {
			for n, line := range strings.Split(text, "\n") {
				if walkDockerFrom.MatchString(line) {
					requireProblem(name, n+1, "FROM")
				}
			}
		}
		if (base == "action.yml" || base == "action.yaml") && !strings.HasPrefix(name, ".github/actions/") && !strings.HasPrefix(name, ".github/workflows/") {
			requireProblem(name, 1, "outside .github/actions/")
		}
		if name == "Makefile" {
			for n, line := range strings.Split(text, "\n") {
				if m := walkMakeAssignment.FindStringSubmatch(line); m != nil && m[2] != "?=" {
					requireProblem(name, n+1, m[2])
				}
			}
		}
		switch {
		case name == "go.mod" || strings.HasPrefix(name, "ci/") && filepath.Base(name) == "go.mod":
			f, err := modfile.Parse(name, []byte(text), nil)
			if err != nil {
				t.Fatalf("%s doesn't parse: %v", name, err)
			}
			for _, r := range f.Require {
				require(name, "module", r.Mod.Path, r.Mod.Version)
			}
			for _, r := range f.Replace {
				if r.New.Version != "" {
					require(name, "module", r.New.Path, r.New.Version)
				}
			}
		case name == "Makefile":
			for _, m := range makeToolLiteral.FindAllStringSubmatch(text, -1) {
				require(name, "module", m[1], m[2])
			}
		case name == "ci/zizmor/rust-toolchain.toml":
			found := false
			for _, line := range strings.Split(text, "\n") {
				if m := rustChannel.FindStringSubmatch(line); m != nil {
					found = true
					require(name, "rust", "rust", m[1])
				}
			}
			if !found {
				t.Errorf("%s has no Rust channel to cross-check", name)
			}
		case strings.HasPrefix(name, ".github/workflows/") || strings.HasPrefix(name, ".github/actions/"):
			if !strings.HasSuffix(name, ".yml") && !strings.HasSuffix(name, ".yaml") {
				continue
			}
			var doc yaml.Node
			if err := yaml.Unmarshal([]byte(text), &doc); err != nil {
				t.Fatalf("%s doesn't parse as YAML: %v", name, err)
			}
			var walk func(*yaml.Node)
			walk = func(node *yaml.Node) {
				if node.Kind == yaml.MappingNode {
					for i := 0; i+1 < len(node.Content); i += 2 {
						if node.Content[i].Value == "uses" {
							if m := usesPin.FindStringSubmatch(node.Content[i+1].Value); m != nil {
								require(name, "action", m[1], m[3])
							}
						}
					}
				}
				for _, child := range node.Content {
					walk(child)
				}
			}
			walk(&doc)
		}
	}
}

// The files' pins all parse, and every kind of pin is present. None of this
// reads the clock, the history or the network, so it runs on every pull
// request.
func TestDependencyPinsAreKnown(t *testing.T) {
	t.Parallel()
	checkDependencyPinsAreKnown(t, trackedFileTexts(t, repoRoot(t)))
}

func checkDependencyPinsAreKnown(t *testing.T, files map[string]string) []dependencyPin {
	t.Helper()
	pins, problems := dependencyPins(files)
	if len(problems) == 0 {
		// A pin the inventory couldn't read would look stale.
		problems = staleEarlyAdoptions(pins)
	}
	for _, p := range problems {
		t.Error(p)
	}
	kinds := map[string]int{}
	for _, p := range pins {
		switch {
		case p.name == toolchainModule:
			kinds["Go"]++
		case p.pkg:
			kinds["Makefile tool"]++
		case p.kind == "module":
			kinds[strings.Split(p.file, "/")[0]+" module"]++
		default:
			kinds[p.kind]++
		}
	}
	for _, kind := range []string{"go.mod module", "ci module", "action", "Makefile tool", "release", "rust", "Go"} {
		if kinds[kind] == 0 {
			t.Errorf("found no %s pins in this tree, so the check reads less than it should: %v", kind, kinds)
		}
	}
	return pins
}

// A version bump past an early adoption passes the age gate, and the entry it
// leaves behind fails until it's deleted.
func TestDependencyPinBumpPastEarlyAdoption(t *testing.T) {
	t.Parallel()
	files := map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.26\n\nrequire github.com/oapi-codegen/runtime v1.7.0\n",
	}
	const old = "github.com/oapi-codegen/runtime v1.7.0"
	const current = "github.com/oapi-codegen/runtime v1.8.0"
	edited := maps.Clone(files)
	edited["go.mod"] = strings.Replace(files["go.mod"], old, current, 1)
	if edited["go.mod"] == files["go.mod"] {
		t.Fatalf("%q isn't in the module fixture, so the bump tests nothing", old)
	}
	pins, problems := dependencyPins(edited)
	if len(problems) > 0 {
		t.Fatalf("reading the bumped tree: %q", problems)
	}
	early := map[string]string{"go.mod " + old: "an early adoption in the fixed fixture"}
	want := "earlyDependencyAdoptions lists go.mod " + old + ", which nothing pins any more. Delete the entry"
	if stale := staleEarlyAdoptionsFrom(pins, early); !slices.Contains(stale, want) {
		t.Errorf("the entry the bump left behind wasn't refused: got %q, want %q", stale, want)
	}
	released := time.Date(2026, 11, 10, 19, 49, 28, 0, time.UTC)
	pinned := released.Add(minReleaseAge)
	records := []releaseRecord{{kind: "module", name: "github.com/oapi-codegen/runtime", version: "v1.8.0", released: released}}
	if _, ok := (dependencyPin{kind: "module", name: "github.com/oapi-codegen/runtime", version: "v1.8.0"}).record(records); !ok {
		t.Fatal("the fixture's v1.8.0 pin doesn't resolve its release record")
	}
	committed := func(string, int) (lineCommit, error) { return lineCommit{at: pinned, commit: "c1"}, nil }
	exceptionsAt := func(string) ([]securityException, error) {
		return nil, errors.New("a week-old bump must not need an exception lookup")
	}
	if got := dependencyAgeProblems(pins, records, committed, pinned, nil, exceptionsAt, nil); len(got) > 0 {
		t.Fatalf("a bump past its early-adoption entry was refused: %q", got)
	}
	if ageProblems := dependencyAgeProblemsWithEarlyAdoptions(pins, records, committed, pinned, nil, exceptionsAt, nil, early); len(ageProblems) > 0 {
		t.Fatalf("a bump past its early-adoption entry was refused: %q", ageProblems)
	}
	young := func(string, int) (lineCommit, error) {
		return lineCommit{at: pinned.Add(-time.Hour), commit: "c1"}, nil
	}
	problems = dependencyAgeProblemsWithEarlyAdoptions(pins, records, young, pinned, nil, exceptionsAt, nil, early)
	if !slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, "a week-old bump must not need an exception lookup") }) {
		t.Fatalf("a one-hour-young bump didn't reach the exception path: %q", problems)
	}
}

func TestDependencyPinsRefuseUnreadShapes(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, file, text, want string }{
		{"a Dockerfile FROM line", "build/Dockerfile", "FROM example.com/base:v1.2.3\n", "build/Dockerfile:1 has a FROM line"},
		{"a Containerfile FROM line", "build/Containerfile", "FROM example.com/base:v1.2.3\n", "build/Containerfile:1 has a FROM line"},
		{"an action.yml outside the local actions", "tools/action.yml", "runs:\n  using: composite\n", "tools/action.yml:1 is an action outside .github/actions/"},
		{"an action.yaml outside the local actions", "tools/action.yaml", "runs:\n  using: composite\n", "tools/action.yaml:1 is an action outside .github/actions/"},
		{"an immediate Makefile version assignment", "Makefile", "TOOL_VERSION := v1.2.3\n", "Makefile:1 assigns TOOL_VERSION with :="},
		{"a recursive Makefile version assignment", "Makefile", "TOOL_VERSION = v1.2.3\n", "Makefile:1 assigns TOOL_VERSION with ="},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			_, problems := dependencyPins(map[string]string{c.file: c.text})
			if !slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, c.want) }) {
				t.Fatalf("no problem says %q: %q", c.want, problems)
			}
		})
	}
}

func TestDependencyPinsRefuse(t *testing.T) {
	t.Parallel()
	files := trackedFileTexts(t, repoRoot(t))
	for _, c := range []struct{ name, file, old, new, want string }{
		{"a Makefile tool nothing installs", "Makefile", "\nGOVULNCHECK_VERSION", "\nNEWTOOL_VERSION ?= v1.0.0\nGOVULNCHECK_VERSION", "nothing installs as package@$(NEWTOOL_VERSION)"},
		{"a tool version: that isn't golangci-lint's", ".github/workflows/ci.yml", "          args: --timeout=5m", "          args: --timeout=5m\n      - run: true\n        with:\n          version: v3.0.0", "only golangci-lint's version: is known"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			edited := maps.Clone(files)
			edited[c.file] = strings.Replace(files[c.file], c.old, c.new, 1)
			if edited[c.file] == files[c.file] {
				t.Fatalf("%q isn't in %s, so the case tests nothing", c.old, c.file)
			}
			_, problems := dependencyPins(edited)
			if !slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, c.want) }) {
				t.Fatalf("no problem says %q: %q", c.want, problems)
			}
		})
	}
}

// The age rule against pins, records and commit times written here, so it
// needs no history: each kind of pin taken up four days after its release is
// refused, a week after passes, a young go.mod module passes with an
// exception and a CI module doesn't, a commit dated after the run is
// refused, and an early adoption passes.
func TestDependencyAgeRefuses(t *testing.T) {
	t.Parallel()
	release := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	sha := strings.Repeat("a", 40)
	tree := func(text, crypto, tool, action, golangci, goVersion string) map[string]string {
		return map[string]string{
			"go.mod":              "module example.com/m\n\ngo 1.26\n\nrequire golang.org/x/text " + text + "\n",
			"ci/gosec/go.mod":     "module example.com/gosec\n\ngo 1.26\n\nrequire golang.org/x/crypto " + crypto + "\n",
			"Makefile":            "GORELEASER_VERSION ?= " + tool + "\n\ninstall:\n\tgo install github.com/goreleaser/goreleaser/v2@$(GORELEASER_VERSION)\n",
			".go-release-version": goVersion + "\n",
			".github/workflows/ci.yml": "jobs:\n  a:\n    steps:\n      - uses: step-security/harden-runner@" + action + "  # v2.24.0\n" +
				"      - uses: golangci/golangci-lint-action@" + strings.Repeat("b", 40) + "  # v9.3.0\n        with:\n          version: " + golangci + "\n",
		}
	}
	records := []releaseRecord{
		{"module", "golang.org/x/text", "v0.3.8", "", release},
		{"module", "golang.org/x/crypto", "v0.60.0", "", release},
		{"tool", "github.com/goreleaser/goreleaser/v2", "v2.20.5", "", release},
		{"module", "golang.org/toolchain", "v0.0.1-go1.27.5.linux-amd64", "", release},
		{"action", "step-security/harden-runner", sha, "v2.24.0", release},
		{"action", "golangci/golangci-lint-action", strings.Repeat("b", 40), "v9.3.0", release.Add(-30 * 24 * time.Hour)},
		{"release", "golangci/golangci-lint", "v2.14.0", "", release},
		{"module", "github.com/getkin/kin-openapi", "v0.152.0", "", release},
	}
	pins, problems := dependencyPins(tree("v0.3.8", "v0.60.0", "v2.20.5", sha, "v2.14.0", "1.27.5"))
	if len(problems) > 0 {
		t.Fatal(problems)
	}
	entry, problems := readSecurityExceptions([]byte("golang.org/x/text v0.3.8 GO-2022-1059 example-approver 2026-12-02 A crafted header stalls the parser.\n"))
	if len(problems) > 0 {
		t.Fatal(problems)
	}
	none := func(string) ([]securityException, error) { return nil, nil }
	check := func(what string, pins []dependencyPin, at, now time.Time, exceptions []securityException, wants ...string) {
		t.Helper()
		committed := func(string, int) (lineCommit, error) { return lineCommit{at: at, commit: "c1"}, nil }
		problems := dependencyAgeProblems(pins, records, committed, now, exceptions, none, nil)
		if len(wants) == 0 && len(problems) > 0 {
			t.Fatalf("%s: refused: %q", what, problems)
		}
		for _, want := range wants {
			if !slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, want) }) {
				t.Fatalf("%s: no problem says %q: %q", what, want, problems)
			}
		}
		if len(wants) > 0 && len(problems) != len(wants) {
			t.Fatalf("%s: %d problems, want %d: %q", what, len(problems), len(wants), problems)
		}
	}
	four := release.Add(4 * 24 * time.Hour)
	check("everything four days after release", pins, four, four, nil,
		"go.mod:5 takes up Go module golang.org/x/text v0.3.8, which came out 2026-12-01T00:00:00Z and was pinned 2026-12-05T00:00:00Z, 96h0m0s later",
		"ci/gosec/go.mod:5 takes up Go module golang.org/x/crypto v0.60.0, which came out 2026-12-01T00:00:00Z and was pinned 2026-12-05T00:00:00Z, 96h0m0s later. A version has to be 7 days old before it's pinned. Commit it again after 2026-12-08T00:00:00Z, or keep the older version. The modules under ci/ build CI's tools",
		"Makefile:1 takes up github.com/goreleaser/goreleaser/v2 v2.20.5 (GORELEASER_VERSION), which came out 2026-12-01T00:00:00Z",
		".github/workflows/ci.yml:4 takes up action step-security/harden-runner@aaaaaaaaaaaa v2.24.0, which came out 2026-12-01T00:00:00Z",
		".github/workflows/ci.yml:7 takes up golangci-lint v2.14.0, which came out 2026-12-01T00:00:00Z",
		".go-release-version:1 takes up Go 1.27.5, which came out 2026-12-01T00:00:00Z")
	check("everything a week after release", pins, release.Add(minReleaseAge), release.Add(minReleaseAge), nil)
	young := func(file string) []dependencyPin {
		return slices.DeleteFunc(slices.Clone(pins), func(p dependencyPin) bool { return p.file != file })
	}
	check("a commit dated after the run", young("go.mod"), release.Add(8*24*time.Hour), four, nil,
		"go.mod:5, Go module golang.org/x/text v0.3.8, was committed 2026-12-09T00:00:00Z, after this run's time, 2026-12-05T00:00:00Z")
	check("a young go.mod module with an exception", young("go.mod"), four, four, entry)
	ciEntry, _ := readSecurityExceptions([]byte("golang.org/x/crypto v0.60.0 GO-2022-1059 example-approver 2026-12-02 A crafted header stalls the parser.\n"))
	check("a young CI module with an exception line", young("ci/gosec/go.mod"), four, four, ciEntry,
		"CI's inputs get no manual security exception. For an explicit override, see ci/dependency-age-overrides.txt for the format: file module version expiry advisory required reason")

	// A deleted line in the pinning commit counts only once the version is a
	// week old at this run. Before then, only the current, validated file counts.
	committed := func(string, int) (lineCommit, error) { return lineCommit{at: four, commit: "c1"}, nil }
	atC1 := func(commit string) ([]securityException, error) {
		if commit != "c1" {
			return nil, fmt.Errorf("read the exceptions at %q, not the pinning commit", commit)
		}
		return entry, nil
	}
	for _, c := range []struct {
		name string
		now  time.Time
		want bool
	}{
		{"still young at the run", release.Add(minReleaseAge - time.Nanosecond), true},
		{"a week old at the run", release.Add(minReleaseAge), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			problems := dependencyAgeProblems(young("go.mod"), records, committed, c.now, nil, atC1, nil)
			if refused := slices.ContainsFunc(problems, func(s string) bool { return strings.Contains(s, "add a line for it to ci/security-exceptions.txt") }); refused != c.want {
				t.Fatalf("refused %t, want %t: %q", refused, c.want, problems)
			}
		})
	}
	if p := dependencyAgeProblems(young("go.mod"), records, committed, release.Add(30*24*time.Hour), nil, none, nil); len(p) == 0 {
		t.Fatal("a version pinned young with no exception then passed")
	}

	early, _ := dependencyPins(map[string]string{"go.mod": "module example.com/m\n\ngo 1.26\n\nrequire github.com/getkin/kin-openapi v0.152.0\n"})
	check("an early adoption", early, four, four, nil)
	// Of a version's pins in one file, the earliest is the one judged.
	twice := append(young(".github/workflows/ci.yml")[:1:1], dependencyPin{file: ".github/workflows/ci.yml", line: 9, kind: "action", name: "step-security/harden-runner", version: sha, tag: "v2.24.0", what: "the same action"})
	byLine := func(_ string, line int) (lineCommit, error) {
		if line == 9 {
			return lineCommit{at: four}, nil
		}
		return lineCommit{at: release.Add(20 * 24 * time.Hour)}, nil
	}
	if p := dependencyAgeProblems(twice, records, byLine, release.Add(30*24*time.Hour), nil, none, nil); !slices.ContainsFunc(p, func(s string) bool {
		return strings.Contains(s, ".github/workflows/ci.yml:9 takes up the same action")
	}) {
		t.Fatalf("the earlier pin of an action wasn't judged: %q", p)
	}
}

func TestVendorHoldHonorsPathBoundary(t *testing.T) {
	t.Parallel()
	pin := dependencyPin{kind: "module", name: "github.com/hashicorpish/example"}
	record := releaseRecord{kind: "module", name: pin.name, released: holds[0].since.Add(time.Hour)}
	if got := dependencyReleaseHold(pin, record); got != nil {
		t.Errorf("a vendor prefix without a path boundary matched the %s hold", got.vendor)
	}
}

func TestDependencyAgeRefusesHeldReleases(t *testing.T) {
	t.Parallel()
	firstHold := holds[0]
	for _, c := range []struct {
		name string
		pin  dependencyPin
	}{
		{"module", dependencyPin{file: "go.mod", line: 5, kind: "module", name: "github.com/hashicorp/go-hclog", version: "v1.6.4", what: "Go module github.com/hashicorp/go-hclog v1.6.4"}},
		{"nested module", dependencyPin{file: "go.mod", line: 6, kind: "module", name: "github.com/hashicorp/hcl/v2", version: "v2.24.0", what: "Go module github.com/hashicorp/hcl/v2 v2.24.0"}},
		{"action", dependencyPin{file: ".github/workflows/ci.yml", line: 8, kind: "action", name: "hashicorp/setup-terraform", version: strings.Repeat("a", 40), what: "action hashicorp/setup-terraform"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			for _, release := range []struct {
				name string
				at   time.Time
				want string
			}{
				{"before the hold", firstHold.since.Add(-24 * time.Hour), ""},
				{"during the hold", firstHold.since.Add(time.Hour), firstHold.vendor + " hold"},
			} {
				t.Run(release.name, func(t *testing.T) {
					pinned := release.at.Add(minReleaseAge)
					record := releaseRecord{kind: c.pin.kind, name: c.pin.name, version: c.pin.version, released: release.at}
					committed := func(string, int) (lineCommit, error) { return lineCommit{at: pinned, commit: "c1"}, nil }
					noExceptions := func(string) ([]securityException, error) { return nil, nil }
					problems := dependencyAgeProblems([]dependencyPin{c.pin}, []releaseRecord{record}, committed, pinned, nil, noExceptions, nil)
					if release.want == "" && len(problems) > 0 {
						t.Fatalf("a release before the hold was refused: %q", problems)
					}
					if release.want != "" && !slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, release.want) }) {
						t.Fatalf("no problem says %q: %q", release.want, problems)
					}
				})
			}
		})
	}
}

// A Dependabot pull request changes only go.mod. Its release time comes from
// the proxy fixture, with no release file or follow-up commit.
func TestDependabotModuleBumpUsesLiveReleaseTime(t *testing.T) {
	t.Parallel()
	files := map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.26\n\nrequire golang.org/x/text v0.3.8\n",
	}
	pins, problems := dependencyPins(files)
	if len(problems) > 0 {
		t.Fatal(problems)
	}
	released := time.Date(2022, 10, 11, 18, 0, 0, 0, time.UTC)
	get := func(u string) ([]byte, error) {
		if u != "https://proxy.golang.org/golang.org/x/text/@v/v0.3.8.info" {
			return nil, fmt.Errorf("unexpected lookup %s", u)
		}
		return []byte(`{"Version":"v0.3.8","Time":"2022-10-11T18:00:00Z"}`), nil
	}
	records, problems := fetchReleases(pins, get)
	if len(problems) > 0 {
		t.Fatal(problems)
	}
	none := func(string) ([]securityException, error) { return nil, nil }
	for _, c := range []struct {
		name                  string
		age                   time.Duration
		want                  string
		forbidExceptionLookup bool
	}{
		{"released exactly a week before the bump", minReleaseAge, "", true},
		{"released less than a week before the bump", 4 * 24 * time.Hour, "Commit it again after 2022-10-18T18:00:00Z, or keep the older version. If v0.3.8 fixes a vulnerability this provider's code calls, add a line for it to ci/security-exceptions.txt", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			pinned := released.Add(c.age)
			committed := func(file string, line int) (lineCommit, error) {
				if file != "go.mod" || line != 5 {
					return lineCommit{}, fmt.Errorf("blamed %s:%d, not the changed requirement", file, line)
				}
				return lineCommit{at: pinned, commit: "dependabot-bump"}, nil
			}
			exceptionsAt := none
			if c.forbidExceptionLookup {
				exceptionsAt = func(string) ([]securityException, error) {
					return nil, errors.New("a module pinned exactly a week after release must not need an exception lookup")
				}
			}
			problems := dependencyAgeProblems(pins, records, committed, pinned, nil, exceptionsAt, nil)
			switch {
			case c.want == "" && len(problems) > 0:
				t.Fatalf("a week-old module was refused: %q", problems)
			case c.want != "" && !slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, c.want) }):
				t.Fatalf("no actionable refusal says %q: %q", c.want, problems)
			}
		})
	}
}

// blameCommits reads git blame once per file, for the pins' lines, in the
// work tree or, when rev is set, in that commit.
func blameCommits(root, rev string, now time.Time) func(string, int) (lineCommit, error) {
	cache := map[string]map[int]lineCommit{}
	return func(file string, line int) (lineCommit, error) {
		if cache[file] == nil {
			lines, err := lineCommits(root, rev, file, now)
			if err != nil {
				return lineCommit{}, err
			}
			cache[file] = lines
		}
		c, ok := cache[file][line]
		if !ok {
			return lineCommit{}, fmt.Errorf("git blame has no line %d in %s", line, file)
		}
		return c, nil
	}
}

var dependencyAge = flag.String("dependency-age", "", `make dependency-age-check: "check" reads git blame for when each version was pinned`)

// make dependency-age-check. It needs the history and reads each version's
// release time from its source, so it runs where CI fetches all of the history
// and can reach the network. It fails in a shallow clone rather than pass on a
// guess. It also holds each security exception's version to the week.
func TestDependenciesWereAWeekOldWhenPinned(t *testing.T) {
	if *dependencyAge != "check" {
		t.Skip("not run: make dependency-age-check runs it with -dependency-age=check")
	}
	root := repoRoot(t)
	files := trackedFileTexts(t, root)
	pins, problems := dependencyPins(files)
	records, more := fetchReleases(pins, getURL)
	problems = append(problems, more...)
	exceptions, more := readSecurityExceptions([]byte(files[exceptionFile]))
	problems = append(problems, more...)
	now := time.Now().UTC()
	exceptionsAt := func(commit string) ([]securityException, error) {
		if commit == "" {
			return exceptions, nil
		}
		list := exec.Command("git", "-C", root, "ls-tree", "--name-only", commit, "--", exceptionFile)
		list.Env = testutil.GitEnv()
		path, err := list.Output()
		if err != nil {
			return nil, fmt.Errorf("check for %s at %s: %w", exceptionFile, commit, err)
		}
		if len(path) == 0 {
			return nil, nil
		}
		show := exec.Command("git", "-C", root, "show", commit+":"+exceptionFile)
		show.Env = testutil.GitEnv()
		raw, err := show.Output()
		if err != nil {
			return nil, fmt.Errorf("read %s at %s: %w", exceptionFile, commit, err)
		}
		entries, _ := readSecurityExceptions(raw)
		return entries, nil
	}
	committed := blameCommits(root, "", now)
	recorded := fetchedReleaseTime(records)
	historical := proxyReleaseTime(getURL)
	released := func(name, version string) (time.Time, error) {
		if at, err := recorded(name, version); err == nil {
			return at, nil
		}
		return historical(name, version)
	}
	overrides := newOverrideRule(root, now, released, committed, t.Logf)
	apply, more := overrides.check(files[overrideFile], pins)
	// A problem in today's override file fails here on its own. Only a pin's
	// own override error yields to a security exception, in dependencyAgeProblems.
	// TestOverrideHistorySettled asserts both.
	problems = append(problems, more...)
	problems = append(problems, dependencyAgeProblems(pins, records, committed, now, exceptions, exceptionsAt, apply)...)
	problems = append(problems, exceptionAgeProblems(exceptions, fetchedReleaseTime(records), now)...)
	for _, p := range problems {
		t.Error(p)
	}
	if len(problems) == 0 {
		t.Logf("%d pins of %d versions passed the %d-day age rule, including exceptions and explicit overrides", len(pins), len(records), int(minReleaseAge.Hours()/24))
	}
}

// fetchRelease is when the pin's version came out, by its source: the Go
// module proxy's time for a module, the later of that and any GitHub release
// for a Go tool, GitHub's publish time for a release, Rust's channel manifest
// date, and for an action, the later of its commit's date and its release's
// publish time, after checking the tag in its comment points at the pinned
// commit.
func fetchRelease(p dependencyPin, get fetcher) (releaseRecord, error) {
	switch {
	case p.kind == "rust":
		t, err := rustReleaseTime(get, p.version)
		return releaseRecord{"rust", "rust", p.version, "", t}, err
	case p.kind == "module" && p.pkg:
		var errs []error
		for path := p.name; strings.Contains(path, "/"); path = path[:strings.LastIndex(path, "/")] {
			t, err := proxyReleaseTime(get)(path, p.version)
			if err == nil {
				t, err = goToolReleaseTime(get, path, p.version, t)
				if err != nil {
					return releaseRecord{}, err
				}
				return releaseRecord{"tool", path, p.version, "", t}, nil
			}
			errs = append(errs, err)
		}
		return releaseRecord{}, fmt.Errorf("no module holding %s at %s: %w", p.name, p.version, errors.Join(errs...))
	case p.kind == "module":
		t, err := proxyReleaseTime(get)(p.name, p.version)
		return releaseRecord{"module", p.name, p.version, "", t}, err
	case p.kind == "release":
		t, err := githubPublished(get, p.name, p.version)
		return releaseRecord{"release", p.name, p.version, "", t}, err
	}
	api := "https://api.github.com/repos/" + p.name + "/commits/"
	var commit struct {
		SHA    string `json:"sha"`
		Commit struct{ Committer struct{ Date time.Time } }
	}
	raw, err := get(api + p.version)
	if err == nil {
		err = json.Unmarshal(raw, &commit)
	}
	if err != nil || commit.Commit.Committer.Date.IsZero() {
		return releaseRecord{}, fmt.Errorf("GitHub's record of %s@%s has no date: %v", p.name, p.version, err)
	}
	out := commit.Commit.Committer.Date
	if p.tag != "" {
		var tagged struct {
			SHA string `json:"sha"`
		}
		if raw, err = get(api + p.tag); err == nil {
			err = json.Unmarshal(raw, &tagged)
		}
		if err != nil || tagged.SHA != p.version {
			return releaseRecord{}, fmt.Errorf("%s's tag %s is commit %q, not the pinned %s: %v", p.name, p.tag, tagged.SHA, p.version, err)
		}
		published, releaseErr := githubPublished(get, p.name, p.tag)
		switch {
		case releaseErr == nil && published.After(out):
			out = published
		case releaseErr != nil && !statusNotFound(releaseErr):
			return releaseRecord{}, fmt.Errorf("GitHub's release %s for %s couldn't be read: %w", p.tag, p.name, releaseErr)
		}
	}
	return releaseRecord{"action", p.name, p.version, p.tag, out}, nil
}

// goToolReleaseTime uses the later of the module proxy time and the GitHub
// release time when the module's repository has that release. A repository
// with no such release keeps the proxy time.
func goToolReleaseTime(get fetcher, modulePath, version string, moduleTime time.Time) (time.Time, error) {
	if !strings.HasPrefix(modulePath, "github.com/") {
		return moduleTime, nil
	}
	parts := strings.Split(modulePath, "/")
	repo := strings.Join(parts[1:3], "/")
	published, err := githubPublished(get, repo, version)
	switch {
	case statusNotFound(err):
		return moduleTime, nil
	case err != nil:
		return time.Time{}, fmt.Errorf("GitHub's release %s for %s couldn't be read: %w", version, repo, err)
	case published.After(moduleTime):
		return published, nil
	default:
		return moduleTime, nil
	}
}

// statusNotFound reports the HTTP 404 getOnce formats for a missing resource.
func statusNotFound(err error) bool {
	return err != nil && strings.HasSuffix(err.Error(), ": 404 Not Found")
}

// rustReleaseTime reads the release date in Rust's own channel manifest.
func rustReleaseTime(get fetcher, version string) (time.Time, error) {
	u := "https://static.rust-lang.org/dist/channel-rust-" + version + ".toml"
	raw, err := get(u)
	if err != nil {
		return time.Time{}, err
	}
	m := rustDate.FindSubmatch(raw)
	if m == nil {
		return time.Time{}, fmt.Errorf("%s has no date field", u)
	}
	// The manifest gives only the day. Count the release from the end of that
	// day, UTC, so a pin can't look older than it is.
	day, err := time.Parse(time.DateOnly, string(m[1]))
	if err != nil {
		return time.Time{}, fmt.Errorf("%s has an unreadable date: %w", u, err)
	}
	return day.AddDate(0, 0, 1), nil
}

func githubPublished(get fetcher, repo, tag string) (time.Time, error) {
	u := "https://api.github.com/repos/" + repo + "/releases/tags/" + tag
	raw, err := get(u)
	if err != nil {
		return time.Time{}, err
	}
	var r struct {
		PublishedAt time.Time `json:"published_at"`
	}
	if err := json.Unmarshal(raw, &r); err != nil || r.PublishedAt.IsZero() {
		return time.Time{}, fmt.Errorf("%s has no publish time: %v", u, err)
	}
	return r.PublishedAt, nil
}

// fetchReleases dates every distinct pinned version and action tag, a few at a time.
// A module requirement and a package-path tool stay distinct even when their
// module path and version are equal, since only the tool has a GitHub lookup.
func fetchReleases(pins []dependencyPin, get fetcher) ([]releaseRecord, []string) {
	distinct := map[string]dependencyPin{}
	for _, p := range pins {
		distinct[strings.Join([]string{p.kind, p.name, p.version, p.tag, fmt.Sprint(p.pkg)}, " ")] = p
	}
	var mu sync.Mutex
	var records []releaseRecord
	var problems []string
	var wg sync.WaitGroup
	limit := make(chan struct{}, 8)
	for _, key := range slices.Sorted(maps.Keys(distinct)) {
		p := distinct[key]
		wg.Go(func() {
			limit <- struct{}{}
			defer func() { <-limit }()
			r, err := fetchRelease(p, get)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				problems = append(problems, fmt.Sprintf("couldn't date %s: %v", p.what, err))
				return
			}
			if !slices.Contains(records, r) {
				records = append(records, r)
			}
		})
	}
	wg.Wait()
	slices.SortFunc(records, func(a, b releaseRecord) int { return strings.Compare(a.String(), b.String()) })
	slices.Sort(problems)
	return records, problems
}

// Dating against source fixtures: a module, a Go tool by package path, an
// action whose release came out after its commit, an action whose tag moved, a
// release, and a source that can't be read.
func TestDependencyReleasesFetch(t *testing.T) {
	t.Parallel()
	sha := strings.Repeat("a", 40)
	sources := map[string]string{
		"proxy.golang.org/golang.org/x/text/@v/v0.3.8.info":                      `{"Version": "v0.3.8", "Time": "2022-10-11T18:00:00Z"}`,
		"proxy.golang.org/github.com/goreleaser/goreleaser/v2/@v/v2.20.5.info":   `{"Version": "v2.20.5", "Time": "2026-11-01T00:00:00Z"}`,
		"proxy.golang.org/github.com/!burnt!sushi/toml/@v/v1.5.0.info":           `{"Version": "v1.5.0", "Time": "2025-03-13T00:00:00Z"}`,
		"api.github.com/repos/step-security/harden-runner/commits/" + sha:        `{"sha": "` + sha + `", "commit": {"committer": {"date": "2026-11-30T00:00:00Z"}}}`,
		"api.github.com/repos/step-security/harden-runner/commits/v2.24.0":       `{"sha": "` + sha + `", "commit": {"committer": {"date": "2026-11-30T00:00:00Z"}}}`,
		"api.github.com/repos/step-security/harden-runner/releases/tags/v2.24.0": `{"published_at": "2026-12-01T00:00:00Z"}`,
		"api.github.com/repos/step-security/harden-runner/commits/v2.23.0":       `{"sha": "` + strings.Repeat("c", 40) + `"}`,
		"api.github.com/repos/step-security/harden-runner/commits/v2.22.0":       `{"sha": "` + sha + `"}`,
		"api.github.com/repos/step-security/harden-runner/commits/v2.21.0":       `{"sha": "` + sha + `"}`,
		"api.github.com/repos/golangci/golangci-lint/releases/tags/v2.13.2":      `{"published_at": "2026-11-02T00:00:00Z"}`,
		"static.rust-lang.org/dist/channel-rust-1.97.0.toml":                     "manifest-version = \"2\"\ndate = \"2026-11-02\"\n",
	}
	get := func(u string) ([]byte, error) {
		if strings.HasSuffix(u, "/releases/tags/v2.21.0") {
			return nil, fmt.Errorf("%s: 503 Service Unavailable", u)
		}
		if r, ok := sources[strings.TrimPrefix(u, "https://")]; ok {
			return []byte(r), nil
		}
		return nil, fmt.Errorf("%s: 404 Not Found", u)
	}
	day := func(s string) time.Time {
		at, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return at
	}
	for _, c := range []struct {
		name string
		pin  dependencyPin
		want releaseRecord
		err  string
	}{
		{"a module", dependencyPin{kind: "module", name: "golang.org/x/text", version: "v0.3.8"}, releaseRecord{"module", "golang.org/x/text", "v0.3.8", "", day("2022-10-11T18:00:00Z")}, ""},
		{"a module with capitals", dependencyPin{kind: "module", name: "github.com/BurntSushi/toml", version: "v1.5.0"}, releaseRecord{"module", "github.com/BurntSushi/toml", "v1.5.0", "", day("2025-03-13T00:00:00Z")}, ""},
		{"a tool by package path", dependencyPin{kind: "module", name: "github.com/goreleaser/goreleaser/v2/cmd/x", version: "v2.20.5", pkg: true},
			releaseRecord{"tool", "github.com/goreleaser/goreleaser/v2", "v2.20.5", "", day("2026-11-01T00:00:00Z")}, ""},
		{"an action released after its commit", dependencyPin{kind: "action", name: "step-security/harden-runner", version: sha, tag: "v2.24.0"},
			releaseRecord{"action", "step-security/harden-runner", sha, "v2.24.0", day("2026-12-01T00:00:00Z")}, ""},
		{"an action whose tag is another commit", dependencyPin{kind: "action", name: "step-security/harden-runner", version: sha, tag: "v2.23.0"}, releaseRecord{}, "tag v2.23.0 is commit \"cccc"},
		{"an action with no release", dependencyPin{kind: "action", name: "step-security/harden-runner", version: sha, tag: "v2.22.0"},
			releaseRecord{"action", "step-security/harden-runner", sha, "v2.22.0", day("2026-11-30T00:00:00Z")}, ""},
		{"an action whose release lookup fails", dependencyPin{kind: "action", name: "step-security/harden-runner", version: sha, tag: "v2.21.0"}, releaseRecord{}, "503 Service Unavailable"},
		{"a release", dependencyPin{kind: "release", name: "golangci/golangci-lint", version: "v2.13.2"}, releaseRecord{"release", "golangci/golangci-lint", "v2.13.2", "", day("2026-11-02T00:00:00Z")}, ""},
		{"a Rust channel", dependencyPin{kind: "rust", name: "rust", version: "1.97.0"}, releaseRecord{"rust", "rust", "1.97.0", "", day("2026-11-03T00:00:00Z")}, ""},
		{"a source that can't be read", dependencyPin{kind: "module", name: "golang.org/x/net", version: "v0.99.0"}, releaseRecord{}, "404 Not Found"},
	} {
		got, err := fetchRelease(c.pin, get)
		switch {
		case c.err == "" && err != nil:
			t.Errorf("%s: %v", c.name, err)
		case c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)):
			t.Errorf("%s: error %v, want one saying %q", c.name, err, c.err)
		case c.err == "" && got != c.want:
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

func TestActionPinsUseTheirOwnTagReleaseDates(t *testing.T) {
	t.Parallel()
	sha := strings.Repeat("a", 40)
	published := map[string]string{
		"v1.0.0": "2026-11-02T00:00:00Z",
		"v1.1.0": "2026-11-20T00:00:00Z",
	}
	get := func(u string) ([]byte, error) {
		for tag, date := range published {
			switch u {
			case "https://api.github.com/repos/example/action/commits/" + sha:
				return []byte(`{"sha":"` + sha + `","commit":{"committer":{"date":"2026-11-01T00:00:00Z"}}}`), nil
			case "https://api.github.com/repos/example/action/commits/" + tag:
				return []byte(`{"sha":"` + sha + `"}`), nil
			case "https://api.github.com/repos/example/action/releases/tags/" + tag:
				return []byte(`{"published_at":"` + date + `"}`), nil
			}
		}
		return nil, fmt.Errorf("unexpected lookup %s", u)
	}
	pins := []dependencyPin{
		{file: ".github/workflows/ci.yml", line: 4, kind: "action", name: "example/action", version: sha, tag: "v1.0.0", what: "older action tag"},
		{file: ".github/workflows/ci.yml", line: 5, kind: "action", name: "example/action", version: sha, tag: "v1.1.0", what: "newer action tag"},
	}
	records := make([]releaseRecord, 0, len(pins))
	for _, p := range pins {
		record, err := fetchRelease(p, get)
		if err != nil {
			t.Fatal(err)
		}
		records = append(records, record)
	}
	pinned := time.Date(2026, 11, 21, 0, 0, 0, 0, time.UTC)
	committed := func(string, int) (lineCommit, error) { return lineCommit{at: pinned, commit: "c1"}, nil }
	noExceptions := func(string) ([]securityException, error) { return nil, nil }
	problems := dependencyAgeProblems(pins, records, committed, pinned, nil, noExceptions, nil)
	if len(problems) != 1 || !strings.Contains(problems[0], "ci.yml:5 takes up newer action tag") || !strings.Contains(problems[0], "came out 2026-11-20T00:00:00Z") {
		t.Fatalf("the two tags weren't dated independently: %q", problems)
	}
}

// A Go tool's commit can reach the proxy before its GitHub release is
// published. The week starts at the later time.
func TestGoToolUsesLaterGitHubRelease(t *testing.T) {
	t.Parallel()
	moduleTime := time.Date(2026, 8, 27, 22, 52, 1, 0, time.UTC)
	published := moduleTime.Add(32 * time.Minute)
	pin := dependencyPin{file: "Makefile", line: 1, kind: "module", name: "github.com/golangci/golangci-lint/v2/cmd/golangci-lint", version: "v2.13.2", pkg: true,
		what: "golangci-lint v2.13.2"}
	get := func(u string) ([]byte, error) {
		switch u {
		case "https://proxy.golang.org/github.com/golangci/golangci-lint/v2/@v/v2.13.2.info":
			return []byte(`{"Version":"v2.13.2","Time":"` + moduleTime.Format(time.RFC3339) + `"}`), nil
		case "https://api.github.com/repos/golangci/golangci-lint/releases/tags/v2.13.2":
			return []byte(`{"published_at":"` + published.Format(time.RFC3339) + `"}`), nil
		default:
			return nil, fmt.Errorf("unexpected lookup %s", u)
		}
	}
	record, err := fetchRelease(pin, get)
	if err != nil {
		t.Fatal(err)
	}
	if !record.released.Equal(published) {
		t.Fatalf("release time is %s, want the GitHub publish time %s", record.released, published)
	}
	for _, c := range []struct {
		name    string
		pinned  time.Time
		refused bool
	}{
		{"a week after the proxy time", moduleTime.Add(minReleaseAge), true},
		{"a week after the GitHub publication", published.Add(minReleaseAge), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			committed := func(string, int) (lineCommit, error) { return lineCommit{at: c.pinned, commit: "c1"}, nil }
			none := func(string) ([]securityException, error) { return nil, nil }
			problems := dependencyAgeProblems([]dependencyPin{pin}, []releaseRecord{record}, committed, c.pinned, nil, none, nil)
			if (len(problems) > 0) != c.refused {
				t.Fatalf("refused %t, want %t: %q", len(problems) > 0, c.refused, problems)
			}
		})
	}
}

// A required module and a Makefile tool can have the same module path and
// version. Only the tool lookup takes the later GitHub release time.
func TestSamePathModuleAndToolRecordsStaySeparate(t *testing.T) {
	t.Parallel()
	const path = "github.com/golangci/golangci-lint/v2"
	const version = "v2.13.2"
	moduleTime := time.Date(2026, 8, 27, 22, 52, 1, 0, time.UTC)
	published := moduleTime.Add(32 * time.Minute)
	get := func(u string) ([]byte, error) {
		switch u {
		case "https://proxy.golang.org/github.com/golangci/golangci-lint/v2/@v/v2.13.2.info":
			return []byte(`{"Version":"v2.13.2","Time":"` + moduleTime.Format(time.RFC3339) + `"}`), nil
		case "https://api.github.com/repos/golangci/golangci-lint/releases/tags/v2.13.2":
			return []byte(`{"published_at":"` + published.Format(time.RFC3339) + `"}`), nil
		default:
			return nil, fmt.Errorf("unexpected lookup %s", u)
		}
	}
	tool := dependencyPin{file: "Makefile", line: 1, kind: "module", name: path, version: version, pkg: true, what: "the tool"}
	module := dependencyPin{file: "go.mod", line: 5, kind: "module", name: path, version: version, what: "the module"}
	records, problems := fetchReleases([]dependencyPin{tool, module}, get)
	if len(problems) > 0 {
		t.Fatal(problems)
	}
	if len(records) != 2 {
		t.Fatalf("got %d release records, want separate module and tool records: %v", len(records), records)
	}
	moduleRecord, ok := module.record(records)
	if !ok || !moduleRecord.released.Equal(moduleTime) {
		t.Errorf("module record is %v, %t, want the proxy time %s", moduleRecord, ok, moduleTime)
	}
	toolRecord, ok := tool.record(records)
	if !ok || !toolRecord.released.Equal(published) {
		t.Errorf("tool record is %v, %t, want the later GitHub time %s", toolRecord, ok, published)
	}
}

// Two pins of one commit can name different tags. Each tag still has to
// resolve to that commit, even when the other pin already dated the commit.
func TestEveryActionTagIsChecked(t *testing.T) {
	t.Parallel()
	sha := strings.Repeat("a", 40)
	get := func(u string) ([]byte, error) {
		switch {
		case strings.HasSuffix(u, "/commits/"+sha), strings.HasSuffix(u, "/commits/v1.0.0"):
			return []byte(`{"sha":"` + sha + `","commit":{"committer":{"date":"2026-11-01T00:00:00Z"}}}`), nil
		case strings.HasSuffix(u, "/commits/v2.0.0"):
			return []byte(`{"sha":"` + strings.Repeat("c", 40) + `"}`), nil
		case strings.HasSuffix(u, "/releases/tags/v1.0.0"):
			return []byte(`{"published_at":"2026-11-02T00:00:00Z"}`), nil
		default:
			return nil, fmt.Errorf("%s: 404 Not Found", u)
		}
	}
	pins := []dependencyPin{
		{kind: "action", name: "example/action", version: sha, tag: "v1.0.0", what: "the first action pin"},
		{kind: "action", name: "example/action", version: sha, tag: "v2.0.0", what: "the second action pin"},
	}
	records, problems := fetchReleases(pins, get)
	if len(records) != 1 {
		t.Errorf("got %d release records, want 1: %v", len(records), records)
	}
	if !slices.ContainsFunc(problems, func(s string) bool {
		return strings.Contains(s, "the second action pin") && strings.Contains(s, "tag v2.0.0")
	}) {
		t.Errorf("the second pin's tag wasn't checked: %q", problems)
	}
}
