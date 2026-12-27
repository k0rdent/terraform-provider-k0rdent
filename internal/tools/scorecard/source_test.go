package main

import (
	"os"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"
)

func TestCIAggregateRejectsCommentOnlyFailureScript(t *testing.T) {
	const config = `jobs:
  ci:
    name: CI
    if: always()
    steps:
      - env:
          JOB_RESULTS: ${{ toJSON(needs) }}
          EXPECTED: ${{ needs.changes.outputs.jobs }}
        run: |
          # .value.result as $result
          # $expected[$job] as $required
          # $required and $result != "success"
          # if [[ -n "$not_ok" ]]
          # exit 1
`
	var ci workflow
	if err := readYAML(fstest.MapFS{ciPath: {Data: []byte(config)}}, ciPath, &ci); err != nil {
		t.Fatal(err)
	}
	want := []string{"CI does not always fail when a required job fails or is skipped"}
	if got := ci.aggregateFailures(); !reflect.DeepEqual(got, want) {
		t.Fatalf("comment-only aggregate returned %v, want %v", got, want)
	}
}

func TestScorecardRecognizesTheCheckedInCISelection(t *testing.T) {
	var ci workflow
	if err := readYAML(os.DirFS("../../.."), ciPath, &ci); err != nil {
		t.Fatal(err)
	}
	if failures := ci.aggregateFailures(); len(failures) > 0 {
		t.Error(failures)
	}
	if !ci.hasCommand("test", "make test-unit") || !ci.hasLintAction() {
		t.Error("the selected unit and lint jobs must run their required checks")
	}
	job := ci.Jobs["test"]
	job.If = strings.Replace(job.If, "['test']", "['docs']", 1)
	ci.Jobs["test"] = job
	if ci.hasCommand("test", "make test-unit") {
		t.Error("the unit gate accepted a different job's selection condition")
	}
}

func TestDependabotSchedulesTheProviderAndScannerModules(t *testing.T) {
	const config = `updates:
  - package-ecosystem: gomod
    directories: [/, /ci/gosec, /ci/gitleaks, /ci/osv-scanner]
    schedule: {interval: weekly}
  - package-ecosystem: github-actions
    directory: /
    schedule: {interval: weekly}
`
	tree := fstest.MapFS{dependabot: {Data: []byte(config)}}
	findings, err := dependabotFailures(tree)
	if err != nil || len(findings) != 0 {
		t.Fatalf("scheduled source trees returned %v, %v", findings, err)
	}
	tree[dependabot].Data = []byte(strings.Replace(config, ", /ci/gosec", "", 1))
	findings, err = dependabotFailures(tree)
	if err != nil || !reflect.DeepEqual(findings, []string{"Dependabot has no scheduled gomod updates for /ci/gosec"}) {
		t.Fatalf("missing scanner schedule returned %v, %v", findings, err)
	}
}

func TestSourceEvidenceDistinguishesDirectSleepFromAPassedClock(t *testing.T) {
	tree := fstest.MapFS{
		"internal/covered/source.go": {Data: []byte("package covered; func execute() {}")},
		"internal/covered/source_test.go": {Data: []byte(`package covered
import ("testing"; clock "time")
func TestSubject(t *testing.T) {
	clock.Sleep(clock.Second)
	_ = clock.Sleep
	t.Skip("fixture unavailable")
	t.Skip()
}
//nolint:example
//nolint:example // reason for the narrower check
`)},
		"internal/uncovered/source.go": {Data: []byte("package uncovered; func execute() {}")},
	}
	paths := []string{"internal/covered/source.go", "internal/covered/source_test.go", "internal/uncovered/source.go"}
	got, err := inspectSource(tree, paths)
	if err != nil {
		t.Fatal(err)
	}
	for _, check := range []struct {
		name      string
		got, want []string
	}{
		{"direct sleeps", got.sleeps, []string{"internal/covered/source_test.go:4"}},
		{"unexplained skips", got.skips, []string{"internal/covered/source_test.go:7"}},
		{"unexplained suppressions", got.nolint, []string{"internal/covered/source_test.go:9"}},
		{"packages without tests", got.untested, []string{"internal/uncovered"}},
	} {
		if !reflect.DeepEqual(check.got, check.want) {
			t.Errorf("%s = %v, want %v", check.name, check.got, check.want)
		}
	}
}

func TestSourceEvidenceRequiresAnExplicitConditionWait(t *testing.T) {
	tree := fstest.MapFS{"fixture_test.go": {Data: []byte(`package fixture
import "time"
func poll() {
	for range 2 { time.Sleep(time.Millisecond) }
	timer := time.NewTimer(time.Millisecond)
	<-timer.C
}
`)}}
	evidence, err := inspectSource(tree, []string{"fixture_test.go"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"fixture_test.go:4"}
	if !reflect.DeepEqual(evidence.sleeps, want) {
		t.Errorf("direct sleeps = %v, want %v", evidence.sleeps, want)
	}
}

func TestSourceCoverageCountsExecutablePackagesAndRunnableEntryPoints(t *testing.T) {
	t.Parallel()
	tree := fstest.MapFS{
		"main.go": {Data: []byte("package main; func main() {}")},
		"main_test.go": {Data: []byte(`package main
import "testing"
func TestMain(m *testing.M) { m.Run() }
func TestEmpty(t *testing.T) {}
func TestWrongSignature(t, other *testing.T) { t.Helper() }
func TestReturned(t *testing.T) bool { return true }
func TestGeneric[A any](t *testing.T) { t.Helper() }
func Testhelper(t *testing.T) { t.Helper() }
`)},
		"cmd/runner/run.go": {Data: []byte("package main; func main() {}; func clamp(v int) int { return max(0, v) }")},
		"cmd/runner/run_test.go": {Data: []byte(`package main
import check "testing"
func TestRun(t *check.T) { if clamp(-1) != 0 { t.Fatal("bad result") } }
`)},
		"internal/fuzz/run.go": {Data: []byte(`package fuzz
import "strings"
func normalize(s string) string { return strings.TrimSpace(s) }
`)},
		"internal/fuzz/run_test.go": {Data: []byte(`package fuzz
import . "testing"
func FuzzRun(f *F) { f.Fuzz(func(t *T, s string) { if normalize(normalize(s)) != normalize(s) { t.Fatal("not idempotent") } }) }
`)},
		"internal/empty/const.go":   {Data: []byte("package empty; const value = 1")},
		"internal/generated/gen.go": {Data: []byte("// Code generated by fixture. DO NOT EDIT.\npackage gen; func run() {}")},
		"internal/fakes/fake.go":    {Data: []byte("package fakes; func run() {}")},
		"internal/tool/ignore.go":   {Data: []byte("//go:build ignore\n\npackage main; func main() {}")},
		"testdata/ignored/main.go":  {Data: []byte("package main; func main() {}")},
	}
	paths := make([]string, 0, len(tree))
	for name := range tree {
		paths = append(paths, name)
	}
	evidence, err := inspectSource(tree, paths)
	if err != nil {
		t.Fatal(err)
	}
	if evidence.packages != 3 || !reflect.DeepEqual(evidence.untested, []string{"."}) {
		t.Fatalf("covered packages = %d, uncovered = %v, want three packages with only root uncovered", evidence.packages, evidence.untested)
	}
}

func TestBareSleepCatchesAliasesAndLeavesLexicalShadowsAlone(t *testing.T) {
	t.Parallel()
	tree := fstest.MapFS{
		"dot_test.go": {Data: []byte(`package demo
import . "time"
func direct() { (Sleep)(0) }
func shadow() { Sleep := func(int) {}; Sleep(0); _ = Sleep }
`)},
		"alias_test.go": {Data: []byte(`package demo
import clock "time"
func direct() { (clock.Sleep)(0) }
func shadow() { clock := struct{ Sleep func(int) }{}; clock.Sleep(0) }
`)},
	}
	evidence, err := inspectSource(tree, []string{"dot_test.go", "alias_test.go"})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"dot_test.go:3", "alias_test.go:3"}; !reflect.DeepEqual(evidence.sleeps, want) {
		t.Errorf("direct sleeps = %v, want %v", evidence.sleeps, want)
	}
}

func TestSkipRequiresASuppliedReason(t *testing.T) {
	t.Parallel()
	tree := fstest.MapFS{"skip_test.go": {Data: []byte(`package demo
import "testing"
func exercise(t, other *testing.T, reason string) {
	t.Skip(" ", "a supplied reason")
	t.Skip(reason)
	t.Skip(" ", "")
	t.Skipf("  ", 1)
	t.SkipNow()
	t.Log("setup is unavailable")
	t.SkipNow()
	t.Logf("setup missing: %s", reason)
	t.SkipNow()
	other.Log("other test")
	t.SkipNow()
	t.Log(" ")
	t.SkipNow()
	if false {}
}
`)}}
	evidence, err := inspectSource(tree, []string{"skip_test.go"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"skip_test.go:6", "skip_test.go:7", "skip_test.go:8", "skip_test.go:14", "skip_test.go:16"}
	if evidence.skipSites != 9 || !reflect.DeepEqual(evidence.skips, want) {
		t.Errorf("reasonless skips = %v out of %d, want %v out of 9", evidence.skips, evidence.skipSites, want)
	}
}

func TestNativeGosecBudgetPinsPackageConstants(t *testing.T) {
	t.Parallel()
	const name = "fixture.go"
	const declaration = `const ExampleTag = "platform/example-tag"`
	const content = "package fixture\n" + declaration + " // #nosec G101 -- This is a platform tag.\n"
	budget := map[gosecSite]string{{file: name, statement: declaration}: "G101"}
	for _, tc := range []struct {
		name, src string
		allowed   bool
	}{
		{"exact", content, true},
		{"changed value", strings.Replace(content, "example-tag", "other-tag", 1), false},
		{"different constant", strings.Replace(content, "ExampleTag", "OtherTag", 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			evidence, err := inspectSource(fstest.MapFS{name: {Data: []byte(tc.src)}}, []string{name})
			if err != nil {
				t.Fatal(err)
			}
			rules, failures := checkGosecBudget(evidence.gosec, budget)
			if tc.allowed && (rules != 1 || len(failures) != 0) {
				t.Fatalf("checked %d rules with failures %v, want one approved rule", rules, failures)
			}
			if !tc.allowed && !strings.Contains(strings.Join(failures, "\n"), "has no approved statement") {
				t.Fatalf("failures = %v, want an unapproved declaration", failures)
			}
		})
	}
}

func TestNativeGosecBudgetFollowsTheApprovedStatement(t *testing.T) {
	t.Parallel()
	const name = "fixture.go"
	const directive = "// #nosec G204 G702 -- the fixture uses a controlled command"
	const statement = "approved := fixture()"
	const content = "package fixture\nfunc (operator) run() {\n" + directive + "\n" + statement + "\n_ = approved\n}\n"
	budget := map[gosecSite]string{{name, "(operator).run", statement}: "G204 G702"}
	for _, tc := range []struct {
		name, src, failure string
	}{
		{"exact", content, ""},
		{"line shift", strings.Replace(content, "func (operator) run() {", "\n\nfunc (operator) run() {\n", 1), ""},
		{"line wrapping", strings.Replace(content, "fixture()", "fixture(\n)", 1), ""},
		{"rule order", strings.Replace(content, "G204 G702", "G702 G204", 1), ""},
		{"bare", strings.Replace(content, directive, "// #nosec", 1), "use // #nosec G<rule> -- <reason>"},
		{"unreasoned", strings.Replace(content, directive, "// #nosec G204 G702 -- ", 1), "use // #nosec G<rule> -- <reason>"},
		{"wildcard", strings.Replace(content, "G204 G702", "*", 1), "use // #nosec G<rule> -- <reason>"},
		{"block", strings.Replace(content, directive, "/* #nosec block */", 1), "use // #nosec G<rule> -- <reason>"},
		{"alias", strings.Replace(content, "// #nosec", "//gosec:disable", 1), "use // #nosec G<rule> -- <reason>"},
		{"widened", strings.Replace(content, "G204 G702", "G115 G204 G702", 1), "differ from the approved"},
		{"same count changed rule", strings.Replace(content, "G204", "G115", 1), "differ from the approved"},
		{"different statement", strings.Replace(content, statement, "approved := anotherFixture()", 1), "has no approved statement"},
		{"different method", strings.Replace(content, " run()", " another()", 1), "has no approved statement"},
		{"different receiver", strings.Replace(content, "(operator)", "(other)", 1), "has no approved statement"},
		{"ambiguous", strings.Replace(content, statement, statement+"\n"+statement, 1), "has no approved statement"},
		{"duplicate comment", strings.Replace(content, directive, directive+"\n"+directive, 1), "duplicates an approved"},
		{"removed", strings.Replace(content, directive, "", 1), "is missing its approved"},
		{"new site", content + "func (other) run() {\n" + directive + "\n" + statement + "\n_ = approved\n}\n", "has no approved statement"},
		{"mention in string", content + "const documentation = \"// #nosec\"\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			evidence, err := inspectSource(fstest.MapFS{name: {Data: []byte(tc.src)}}, []string{name})
			if err != nil {
				t.Fatal(err)
			}
			rules, failures := checkGosecBudget(evidence.gosec, budget)
			if tc.failure == "" {
				if rules != 2 || len(failures) != 0 {
					t.Fatalf("checked %d rules with failures %v, want two rules with no failures", rules, failures)
				}
			} else if !strings.Contains(strings.Join(failures, "\n"), tc.failure) {
				t.Fatalf("failures = %v, want %q", failures, tc.failure)
			}
		})
	}
}
