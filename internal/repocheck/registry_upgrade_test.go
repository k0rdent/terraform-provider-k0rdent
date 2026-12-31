package repocheck

import (
	"regexp"
	"strings"
	"testing"
)

var breakingChangeSurface = regexp.MustCompile(`(?m)^\* ([^:]+):`)
var minorMigrationHeading = regexp.MustCompile("(?m)^## `([^`]+)`\\n")

func TestRegistryMinorUpgradeCoversBreakingChanges(t *testing.T) {
	root := repoRoot(t)
	changelog := requirePageText(t, root, "CHANGELOG.md")
	_, release, ok := strings.Cut(changelog, "\n## 0.2.0 (")
	if !ok {
		t.Fatal("CHANGELOG.md is missing version 0.2.0")
	}
	release, _, _ = strings.Cut(release, "\n## ")
	_, changes, ok := strings.Cut(release, "\nBREAKING CHANGES:\n")
	if !ok {
		t.Fatal("0.2.0 is missing BREAKING CHANGES")
	}
	changes, _, _ = strings.Cut(changes, "\nNOTES:")
	entries := breakingChangeSurface.FindAllStringSubmatch(changes, -1)
	page := requirePageText(t, root, "docs/guides/upgrade-to-0-2.md")
	headings := minorMigrationHeading.FindAllStringSubmatchIndex(page, -1)
	if len(entries) == 0 || len(entries) != len(headings) {
		t.Fatalf("0.2.0 has %d breaking changes and %d migration headings", len(entries), len(headings))
	}
	for i, heading := range headings {
		if got := page[heading[2]:heading[3]]; got != entries[i][1] {
			t.Errorf("migration %d = %q, want %q", i+1, got, entries[i][1])
		}
		stop := len(page)
		if i+1 < len(headings) {
			stop = headings[i+1][0]
		}
		section := page[heading[1]:stop]
		if strings.Count(section, "```hcl\n") != 2 || !strings.Contains(section, "**State impact**") {
			t.Errorf("migration %s needs before and after HCL and state impact", entries[i][1])
		}
	}
}

func TestRegistryUpgradeDescribesInfiniBandRollback(t *testing.T) {
	root := repoRoot(t)
	page := requirePageText(t, root, "docs/guides/upgrade-to-1-0.md")
	for _, want := range []string{
		"set both `infiniband.index0` and `infiniband.ip_over_ib` when you create it",
		"Keep the workspace on v0.2.0",
		"restore the v0.2.0 configuration, version constraint, and lock file",
	} {
		if !strings.Contains(strings.Join(strings.Fields(page), " "), want) {
			t.Errorf("the upgrade guide must say %q", want)
		}
	}
}
