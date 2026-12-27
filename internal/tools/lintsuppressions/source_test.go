package main

import (
	"path"
	"strings"
	"testing"
	"testing/fstest"
)

func TestNativeGosecBudgetFollowsTheApprovedStatement(t *testing.T) {
	t.Parallel()
	const name = "fixture.go"
	const directive = "// #nosec G204 G702 -- the fixture uses a controlled command"
	const statement = "approved := fixture()"
	const content = "package fixture\nfunc (operator) run() {\n" + directive + "\n" + statement + "\n_ = approved\n}\n"
	budget := map[gosecApproval]int{{gosecSite{path.Dir(name), statement}, "G204 G702"}: 1}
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
		{"widened", strings.Replace(content, "G204 G702", "G115 G204 G702", 1), "has no approved statement"},
		{"same count changed rule", strings.Replace(content, "G204", "G115", 1), "has no approved statement"},
		{"different statement", strings.Replace(content, statement, "approved := anotherFixture()", 1), "has no approved statement"},
		{"different method", strings.Replace(content, " run()", " another()", 1), ""},
		{"different receiver", strings.Replace(content, "(operator)", "(other)", 1), ""},
		{"repeated unsuppressed statement", strings.Replace(content, statement, statement+"\n"+statement, 1), ""},
		{"duplicate comment", strings.Replace(content, directive, directive+"\n"+directive, 1), "duplicates an approved"},
		{"removed", strings.Replace(content, directive, "", 1), ""},
		{"new site", content + "func (other) run() {\n" + directive + "\n" + statement + "\n_ = approved\n}\n", "duplicates an approved"},
		{"mention in string", content + "const documentation = \"// #nosec\"\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			evidence, err := inspectSource(fstest.MapFS{name: {Data: []byte(tc.src)}}, []string{name})
			if err != nil {
				t.Fatal(err)
			}
			rules, failures := checkGosecBudget(evidence.gosec, budget)
			if tc.failure == "" {
				if len(failures) != 0 {
					t.Fatalf("checked %d rules with failures %v, want two rules with no failures", rules, failures)
				}
			} else if !strings.Contains(strings.Join(failures, "\n"), tc.failure) {
				t.Fatalf("failures = %v, want %q", failures, tc.failure)
			}
		})
	}
}

func TestNativeGosecBudgetPinsPackageConstants(t *testing.T) {
	t.Parallel()
	const name = "fixture.go"
	const declaration = `const ExampleTag = "platform/example-tag"`
	const content = "package fixture\n" + declaration + " // #nosec G101 -- This is a platform tag.\n"
	budget := map[gosecApproval]int{{gosecSite{path.Dir(name), declaration}, "G101"}: 1}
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
