package repocheck

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// .goreleaser.yaml defines the release platforms. The Makefile's
// RELEASE_PLATFORMS is shared by cross-build and vulncheck. The archive
// validator expects one archive for each platform. Adding a platform to the
// release config alone fails validation, but dropping one from the Makefile
// would otherwise stop it from being compiled or scanned on pull requests.
// Check both lists against the release config, and check that vulncheck uses
// the shared list.

// goreleaserPlatforms is every os_arch the builds in .goreleaser.yaml make:
// each build's goos by its goarch, less its ignore entries.
func goreleaserPlatforms(text string) ([]string, error) {
	var config struct {
		Builds []struct {
			ID      string              `yaml:"id"`
			Goos    []string            `yaml:"goos"`
			Goarch  []string            `yaml:"goarch"`
			Ignore  []map[string]string `yaml:"ignore"`
			Targets []string            `yaml:"targets"`
			Goarm   []string            `yaml:"goarm"`
			Goamd64 []string            `yaml:"goamd64"`
		} `yaml:"builds"`
	}
	if err := yaml.Unmarshal([]byte(text), &config); err != nil {
		return nil, fmt.Errorf(".goreleaser.yaml: %w", err)
	}
	if len(config.Builds) == 0 {
		return nil, fmt.Errorf(".goreleaser.yaml has no builds")
	}
	var platforms []string
	for _, b := range config.Builds {
		if len(b.Targets) > 0 || len(b.Goarm) > 0 || len(b.Goamd64) > 0 {
			return nil, fmt.Errorf(".goreleaser.yaml build %s sets targets, goarm or goamd64, which this check doesn't read", b.ID)
		}
		for _, goos := range b.Goos {
			for _, goarch := range b.Goarch {
				if ignoredBuildPlatform(b.Ignore, goos, goarch) {
					continue
				}
				platforms = append(platforms, goos+"_"+goarch)
			}
		}
	}
	slices.Sort(platforms)
	return slices.Compact(platforms), nil
}

func ignoredBuildPlatform(rules []map[string]string, goos, goarch string) bool {
	return slices.ContainsFunc(rules, func(rule map[string]string) bool {
		return (rule["goos"] == "" || rule["goos"] == goos) && (rule["goarch"] == "" || rule["goarch"] == goarch)
	})
}

var makePlatforms = regexp.MustCompile(`(?m)^RELEASE_PLATFORMS\s*:?=\s*(.*)$`)

// makefilePlatforms is RELEASE_PLATFORMS, as os_arch.
func makefilePlatforms(text string) ([]string, error) {
	m := makePlatforms.FindAllStringSubmatch(text, -1)
	if len(m) != 1 {
		return nil, fmt.Errorf("the Makefile sets RELEASE_PLATFORMS %d times, not once", len(m))
	}
	var platforms []string
	for _, p := range strings.Fields(m[0][1]) {
		platforms = append(platforms, strings.Replace(p, "/", "_", 1))
	}
	slices.Sort(platforms)
	return platforms, nil
}

// artifactPlatforms is the release tool's releasePlatforms, read from its
// source: the tool is a main package, so it can't be imported.
func artifactPlatforms(src string) ([]string, error) {
	file, err := parser.ParseFile(token.NewFileSet(), "artifacts.go", src, 0)
	if err != nil {
		return nil, err
	}
	var entries []ast.Expr
	ast.Inspect(file, func(n ast.Node) bool {
		spec, ok := n.(*ast.ValueSpec)
		if !ok || len(spec.Names) != 1 || spec.Names[0].Name != "releasePlatforms" || len(spec.Values) != 1 {
			return true
		}
		lit, ok := spec.Values[0].(*ast.CompositeLit)
		if !ok {
			return false
		}
		entries = lit.Elts
		return false
	})
	if len(entries) == 0 {
		return nil, fmt.Errorf("artifacts.go has no releasePlatforms entries")
	}
	platforms := make([]string, 0, len(entries))
	for _, entry := range entries {
		name, err := releasePlatformName(entry)
		if err != nil {
			return nil, err
		}
		platforms = append(platforms, name)
	}
	slices.Sort(platforms)
	return platforms, nil
}

func releasePlatformName(entry ast.Expr) (string, error) {
	literal, ok := entry.(*ast.CompositeLit)
	if !ok {
		return "", fmt.Errorf("releasePlatforms entries must be platform literals")
	}
	for _, element := range literal.Elts {
		field, ok := element.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		key, ok := field.Key.(*ast.Ident)
		if !ok || key.Name != "name" {
			continue
		}
		if value, ok := field.Value.(*ast.BasicLit); ok && value.Kind == token.STRING {
			return strconv.Unquote(value.Value)
		}
	}
	return "", fmt.Errorf("releasePlatforms entry must name its platform as a string literal")
}

var crossBuildLoop = regexp.MustCompile(`(?m)^\t@for[ \t]+p[ \t]+in[ \t]+\$\(RELEASE_PLATFORMS\)[ \t]*;[ \t]*do[ \t]+\\$`)

func releasePlatformProblems(goreleaser, makefile, artifacts string) []string {
	want, err := goreleaserPlatforms(goreleaser)
	if err != nil {
		return []string{err.Error()}
	}
	var problems []string
	if !strings.Contains(vulncheckRecipe(makefile), "\n\tfor p in $(RELEASE_PLATFORMS); do \\") {
		problems = append(problems, "make vulncheck doesn't loop over RELEASE_PLATFORMS")
	}
	crossBuild := sectionAfter(makefile, regexp.MustCompile(`^cross-build:`), regexp.MustCompile(`^[^\t]`))
	if !crossBuildLoop.MatchString(crossBuild) {
		problems = append(problems, "make cross-build doesn't loop over RELEASE_PLATFORMS")
	}
	for _, c := range []struct {
		where string
		read  func(string) ([]string, error)
		text  string
	}{
		{"the Makefile's RELEASE_PLATFORMS", makefilePlatforms, makefile},
		{"releasePlatforms in internal/tools/release/artifacts.go", artifactPlatforms, artifacts},
	} {
		got, err := c.read(c.text)
		if err != nil {
			problems = append(problems, err.Error())
			continue
		}
		if !slices.Equal(got, want) {
			problems = append(problems, fmt.Sprintf("%s is %v, and .goreleaser.yaml builds %v", c.where, got, want))
		}
	}
	return problems
}

func readReleasePlatformFiles(t *testing.T) (goreleaser, makefile, artifacts string) {
	t.Helper()
	root := repoRoot(t)
	var texts [3]string
	for i, f := range []string{".goreleaser.yaml", "Makefile", filepath.Join("internal", "tools", "release", "artifacts.go")} {
		raw, err := os.ReadFile(filepath.Join(root, f))
		if err != nil {
			t.Fatal(err)
		}
		texts[i] = string(raw)
	}
	return texts[0], texts[1], texts[2]
}

func assertReleaseTestSelection(t *testing.T, goos, goarch, name string, want bool) {
	t.Helper()
	dir := filepath.Join(repoRoot(t), "internal", "tools", "release")
	cmd := exec.CommandContext(t.Context(), "go", "list", "-f", "{{range .TestGoFiles}}{{println .}}{{end}}", ".")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOOS="+goos, "GOARCH="+goarch, "CGO_ENABLED=0")
	output, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	var selected []string
	for _, file := range strings.Fields(string(output)) {
		raw, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "func "+name+"(") {
			selected = append(selected, file)
		}
	}
	if got := len(selected) != 0; got != want {
		t.Errorf("%s/%s: %s selected from %v, want selected = %v", goos, goarch, name, selected, want)
	}
}

func TestCancellationCasesRequireHardwareRunner(t *testing.T) {
	for _, name := range []string{
		"TestHardwareCancellationWaitsForGroupCleanup",
		"TestHardwareCancellationKillsStubbornChildrenAtDeadline",
	} {
		assertReleaseTestSelection(t, "solaris", "amd64", name, false)
		assertReleaseTestSelection(t, "aix", "ppc64", name, false)
		assertReleaseTestSelection(t, "linux", "amd64", name, true)
	}
}

func TestSkippedReleaseCaseRequiresHardwareRunner(t *testing.T) {
	const name = "TestRunMakeRejectsASkippedRequiredReleaseCase"
	assertReleaseTestSelection(t, "windows", "amd64", name, false)
	assertReleaseTestSelection(t, "linux", "amd64", name, true)
}

func TestReleasePackageCompilesOnSolarisAndAIX(t *testing.T) {
	for _, platform := range []struct {
		goos, goarch string
	}{
		{"solaris", "amd64"},
		{"aix", "ppc64"},
	} {
		t.Run(platform.goos, func(t *testing.T) {
			binary := filepath.Join(t.TempDir(), "release.test")
			cmd := exec.Command("go", "test", "-c", "-o", binary, "./internal/tools/release")
			cmd.Dir = repoRoot(t)
			cmd.Env = append(os.Environ(), "GOOS="+platform.goos, "GOARCH="+platform.goarch, "CGO_ENABLED=0")
			if output, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("cross-compilation failed: %v\n%s", err, output)
			}
		})
	}
}

func TestReleasePlatformsAgree(t *testing.T) {
	t.Parallel()
	if problems := releasePlatformProblems(readReleasePlatformFiles(t)); len(problems) > 0 {
		t.Fatalf("the release platforms differ:\n%s", strings.Join(problems, "\n"))
	}
}

func TestCrossBuildWhitespace(t *testing.T) {
	t.Parallel()
	goreleaser, makefile, artifacts := readReleasePlatformFiles(t)
	for _, tc := range []struct{ name, old, new string }{
		{"between loop words", "@for p in $(RELEASE_PLATFORMS)", "@for p  in $(RELEASE_PLATFORMS)"},
		{"before semicolon", "@for p in $(RELEASE_PLATFORMS); do", "@for p in $(RELEASE_PLATFORMS) ; do"},
		{"after semicolon", "@for p in $(RELEASE_PLATFORMS); do", "@for p in $(RELEASE_PLATFORMS);do"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			edited := strings.Replace(makefile, tc.old, tc.new, 1)
			if problems := releasePlatformProblems(goreleaser, edited, artifacts); len(problems) > 0 {
				t.Fatalf("a valid cross-build loop with shell whitespace was refused: %q", problems)
			}
		})
	}
}

// Each drift still fails, one file at a time.
func TestReleasePlatformsRefuse(t *testing.T) {
	t.Parallel()
	goreleaser, makefile, artifacts := readReleasePlatformFiles(t)
	replace := func(t *testing.T, text, old, repl string) string {
		t.Helper()
		if !strings.Contains(text, old) {
			t.Fatalf("no %q to replace", old)
		}
		return strings.Replace(text, old, repl, 1)
	}
	for _, c := range []struct {
		name                            string
		goreleaser, makefile, artifacts func(t *testing.T) string
		want                            string
	}{
		{"a platform dropped from the Makefile", nil,
			func(t *testing.T) string { return replace(t, makefile, " windows/amd64", "") }, nil, "the Makefile's RELEASE_PLATFORMS"},
		{"a platform added to the Makefile", nil,
			func(t *testing.T) string {
				return replace(t, makefile, " windows/amd64", " windows/amd64 windows/arm64")
			}, nil, "the Makefile's RELEASE_PLATFORMS"},
		{"a cross-build loop that skips the release platforms", nil,
			func(t *testing.T) string {
				return replace(t, makefile, "\t@for p in $(RELEASE_PLATFORMS)", "\t@for p in linux/amd64")
			}, nil, "make cross-build doesn't loop over RELEASE_PLATFORMS"},
		{"a vulncheck loop that skips the release platforms", nil,
			func(t *testing.T) string {
				return replace(t, makefile, "\n\tfor p in $(RELEASE_PLATFORMS)", "\n\tfor p in linux/amd64")
			}, nil, "make vulncheck doesn't loop over RELEASE_PLATFORMS"},
		{"a platform dropped from the release tool", nil, nil,
			func(t *testing.T) string {
				return replace(t, artifacts, `{name: "windows_amd64", binarySuffix: ".exe"},`, "")
			}, "releasePlatforms in internal/tools/release/artifacts.go"},
		{"goreleaser building a platform no other list has",
			func(t *testing.T) string {
				return replace(t, goreleaser, "    ignore:\n      - goos: windows\n        goarch: arm64\n", "")
			}, nil, nil,
			"and .goreleaser.yaml builds [darwin_amd64 darwin_arm64 linux_amd64 linux_arm64 windows_amd64 windows_arm64]"},
		{"goreleaser targets this check can't read",
			func(t *testing.T) string {
				return replace(t, goreleaser, "    goos:\n", "    targets: [linux_amd64]\n    goos:\n")
			}, nil, nil,
			"doesn't read"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			g, m, a := goreleaser, makefile, artifacts
			if c.goreleaser != nil {
				g = c.goreleaser(t)
			}
			if c.makefile != nil {
				m = c.makefile(t)
			}
			if c.artifacts != nil {
				a = c.artifacts(t)
			}
			problems := strings.Join(releasePlatformProblems(g, m, a), "\n")
			if !strings.Contains(problems, c.want) {
				t.Errorf("want a problem naming %q, got:\n%s", c.want, problems)
			}
		})
	}
}
