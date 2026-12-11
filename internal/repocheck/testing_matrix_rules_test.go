package repocheck

import (
	"strings"
	"testing"
)

// The testing matrix's rules, on a made-up resource, so `make test` proves
// them without the acceptance suite's record.

func rulesAttrs() map[string][]matrixAttr {
	return map[string][]matrixAttr{"example_thing": {
		{Path: "name", Kind: "optional", Needs: map[cell]bool{cellImport: true, cellUpdate: true}},
		{Path: "id", Kind: "required", Replaces: replacesAlways, Needs: map[cell]bool{cellImport: true}},
	}}
}

func rulesCoverage() coverage {
	cov := coverage{}
	cov.add(cellKey{"example_thing", "name", cellImport}, "TestAccImport_TenManagedResources", "")
	cov.add(cellKey{"example_thing", "id", cellImport}, "TestAccImport_TenManagedResources", "")
	return cov
}

func TestTheMatrixPassesWhenEveryCellIsCoveredOrGapped(t *testing.T) {
	gaps := map[cellKey]bool{{"example_thing", "name", cellUpdate}: true}
	if p := matrixProblems(rulesAttrs(), rulesCoverage(), gaps, nil); len(p) != 0 {
		t.Fatalf("want no problems, got %q", p)
	}
}

func TestTheMatrixFailsOnACellWithNoTestAndNoGap(t *testing.T) {
	p := matrixProblems(rulesAttrs(), rulesCoverage(), map[cellKey]bool{}, nil)
	if len(p) != 1 || !strings.Contains(p[0], "example_thing name update: no test covers it") ||
		!strings.Contains(p[0], "add the line `example_thing name update`") {
		t.Fatalf("want the missing update cell named, got %q", p)
	}
}

func TestTheMatrixFailsOnAGapATestCovers(t *testing.T) {
	gaps := map[cellKey]bool{
		{"example_thing", "name", cellUpdate}: true,
		{"example_thing", "id", cellImport}:   true,
	}
	p := matrixProblems(rulesAttrs(), rulesCoverage(), gaps, nil)
	if len(p) != 1 || !strings.Contains(p[0], "example_thing id import: listed as a gap, but TestAccImport_TenManagedResources covers it: drop its line") {
		t.Fatalf("want the covered gap named, got %q", p)
	}
}

func TestTheMatrixFailsOnAGapTheSchemaDoesntHave(t *testing.T) {
	gaps := map[cellKey]bool{
		{"example_thing", "name", cellUpdate}:   true,
		{"example_thing", "id", cellUpdate}:     true, // always replaces, so no update cell
		{"example_thing", "colour", cellImport}: true,
	}
	p := matrixProblems(rulesAttrs(), rulesCoverage(), gaps, nil)
	if len(p) != 2 || !strings.Contains(p[0], "example_thing colour import: listed as a gap, but the schema has no such cell") ||
		!strings.Contains(p[1], "example_thing id update: listed as a gap, but the schema has no such cell") {
		t.Fatalf("want both cells the schema lacks named, got %q", p)
	}
}

func TestTheGapListTakesImportAndUpdateLines(t *testing.T) {
	gaps, err := parseGaps("# a comment\n\nexample_thing name import\nexample_thing name update\n")
	if err != nil {
		t.Fatal(err)
	}
	if len(gaps) != 2 || !gaps[cellKey{"example_thing", "name", cellImport}] || !gaps[cellKey{"example_thing", "name", cellUpdate}] {
		t.Fatalf("got %v", gaps)
	}
}

// A gap line for an upgrade would excuse nothing, so it's refused with where
// upgrades are gated.
func TestTheGapListRefusesAnUpgradeLine(t *testing.T) {
	_, err := parseGaps("example_thing name import\nexample_thing name upgrade\n")
	if err == nil || !strings.Contains(err.Error(), "line 2: want `<resource> <attribute path> <import|update>`") ||
		!strings.Contains(err.Error(), "make upgrade-test gates upgrades") {
		t.Fatalf("want the upgrade line refused, got %v", err)
	}
}

func TestTheMatrixFailsOnABinaryThatWasntToldItsTest(t *testing.T) {
	gaps := map[cellKey]bool{{"example_thing", "name", cellUpdate}: true}
	p := matrixProblems(rulesAttrs(), rulesCoverage(), gaps, []string{"example_thing"})
	if len(p) != 1 || !strings.Contains(p[0], "recorded example_thing cells without being told its test") {
		t.Fatalf("want the unnamed binary named, got %q", p)
	}
}

// A run where a test skipped names the tests and says to run them, not to
// regenerate the page from a record that lacks their cells.
func TestARecordWhereTestsSkippedNamesThem(t *testing.T) {
	msg := unfinished("record.jsonl", []string{"TestAccQuery (terraform 1.13.0 has no `terraform query`)"})
	if !strings.Contains(msg, "tests skipped: TestAccQuery (terraform 1.13.0 has no `terraform query`)") ||
		strings.Contains(msg, matrixRegenerate) {
		t.Fatalf("want the skipped test named and no %q, got %q", matrixRegenerate, msg)
	}
}

func TestTheMatrixSaysWhichChangeASometimesReplacingAttributeSaw(t *testing.T) {
	attrs := map[string][]matrixAttr{"example_thing": {{Path: "ssh_access", Kind: "optional", Replaces: replacesSometimes,
		Needs: map[cell]bool{cellUpdate: true}}}}
	cov := coverage{}
	k := cellKey{"example_thing", "ssh_access", cellUpdate}
	cov.add(k, "TestAccSSHAccess", "replace")
	cov.add(k, "TestAccEmptySSHAccess", "update")
	page := renderMatrix([]string{"example_thing"}, attrs, cov, nil)
	if !strings.Contains(page, "\n| `ssh_access` | optional | sometimes replaces | n/a () | `TestAccEmptySSHAccess` (update), `TestAccSSHAccess` (replace) |\n") {
		t.Fatalf("want the row to say update and replace:\n%s", page)
	}
}

// The page has no upgrade column, so a new release tag can't change it.
func TestThePageShowsImportAndUpdateOnly(t *testing.T) {
	page := renderMatrix([]string{"example_thing"}, rulesAttrs(), rulesCoverage(), nil)
	if !strings.Contains(page, "| Attribute | Kind | Changes | Import | Update |\n") ||
		!strings.Contains(page, "| `name` | optional | in place | `TestAccImport_TenManagedResources` | **missing** |\n") ||
		strings.Contains(page, "| Upgrade |") {
		t.Fatalf("want import and update columns only:\n%s", page)
	}
	if !strings.Contains(page, "`make upgrade-test` is what gates them") {
		t.Fatalf("want the page to say where upgrades are gated:\n%s", page)
	}
}
