package repocheck

import (
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/tools/releasenotes"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/tools/schemadocs"
)

func TestRegistryDeprecationPolicy(t *testing.T) {
	root := repoRoot(t)
	requirePageText(t, root, "docs/guides/compatibility.md",
		"](release-notes.md)", "90 days", "one minor release",
		"## Pin and downgrade", "### What counts as a breaking change",
		"### When the platform removes an operation or field")
}

func TestRegistryDeprecationsMatchSchema(t *testing.T) {
	root := repoRoot(t)
	policy := requirePageText(t, root, "docs/guides/compatibility.md")
	changelog := requirePageText(t, root, "CHANGELOG.md")
	released := releasenotes.ReleasedMajor([]byte(changelog))
	version := fmt.Sprintf("v%d.0.0", released+1)
	guidePath := fmt.Sprintf("docs/guides/upgrade-to-%d-0.md", released+1)

	inventory := currentDeprecations(t, markdownSection(policy, "## Current deprecations"))
	deprecated := schemadocs.SchemaDeprecations(t.Context(), provider.New("docs")())
	if len(deprecated) == 0 && len(inventory) == 0 {
		return
	}

	guide := requirePageText(t, root, guidePath, "## Pin and downgrade")
	migrations := migrationHeadings(t, markdownSection(guide, "## Deprecations"))
	notes := changelogNotes(changelog)
	for _, item := range deprecated {
		id := item.Surface
		if item.Path != "" {
			id += "." + item.Path
		}
		t.Run(id, func(t *testing.T) {
			checkDeprecationDocs(t, root, item, version, inventory[id], migrations[id], notes)
		})
		delete(inventory, id)
		delete(migrations, id)
	}
	for id := range inventory {
		t.Errorf("Current deprecations lists %s but its schema has no DeprecationMessage", id)
	}
	for id := range migrations {
		t.Errorf("the upgrade guide lists %s but its schema has no DeprecationMessage", id)
	}
}

var deprecationRow = regexp.MustCompile("^[|] \\[`([^`]+)`\\]\\(([^)]+)\\) [|] (v[0-9]+\\.0\\.0) [|] (.+) [|]$")

func currentDeprecations(t *testing.T, section string) map[string]string {
	t.Helper()
	rows := map[string]string{}
	for line := range strings.SplitSeq(section, "\n") {
		if !strings.HasPrefix(line, "|") || strings.HasPrefix(line, "| ---") || strings.HasPrefix(line, "| Deprecated element |") {
			continue
		}
		match := deprecationRow.FindStringSubmatch(line)
		if match == nil {
			t.Errorf("malformed Current deprecations row: %s", line)
			continue
		}
		if _, present := rows[match[1]]; present {
			t.Errorf("duplicate Current deprecations entry for %s", match[1])
		}
		rows[match[1]] = match[2] + " " + match[3]
	}
	return rows
}

var migrationHeading = regexp.MustCompile("(?m)^### `([^`]+)`$")

func migrationHeadings(t *testing.T, section string) map[string]string {
	t.Helper()
	headings := migrationHeading.FindAllStringSubmatchIndex(section, -1)
	migrations := map[string]string{}
	for i, match := range headings {
		id := section[match[2]:match[3]]
		if _, present := migrations[id]; present {
			t.Errorf("duplicate upgrade heading for %s", id)
		}
		end := len(section)
		if i+1 < len(headings) {
			end = headings[i+1][0]
		}
		migrations[id] = section[match[1]:end]
	}
	return migrations
}

func markdownSection(body, heading string) string {
	_, section, _ := strings.Cut(body, "\n"+heading+"\n")
	section, _, _ = strings.Cut(section, "\n## ")
	return section
}

func checkDeprecationDocs(t *testing.T, root string, item schemadocs.SchemaDeprecation, version, row, migration string, notes []string) {
	t.Helper()
	if item.RemovalVersion != version {
		t.Errorf("DeprecationMessage must name the next major %s, got %q", version, item.RemovalVersion)
	}
	if row != "../"+item.Page+" "+version {
		t.Errorf("Current deprecations needs an entry linking %s and naming %s", item.Page, version)
	}
	page := requirePageText(t, root, "docs/"+item.Page)
	if !hasDeprecationBanner(page, item.Path, version) {
		t.Errorf("docs/%s needs a Deprecated banner naming %s", item.Page, version)
	}
	if !hasDeprecationNote(notes, item, version) {
		t.Errorf("CHANGELOG.md needs a NOTES entry naming %s", version)
	}
	if strings.Count(migration, "\n```hcl\n") < 2 || !strings.Contains(migration, "**State impact**") {
		t.Error("the upgrade guide needs a heading with before and after HCL and state impact")
	}
}

func hasDeprecationBanner(page, path, version string) bool {
	for line := range strings.SplitSeq(page, "\n") {
		if path == "" && strings.HasPrefix(line, "**Deprecated:** ") && strings.Contains(line, version) {
			return true
		}
		if path != "" && strings.Contains(line, "`"+path+"` **Deprecated:** ") && strings.Contains(line, version) {
			return true
		}
	}
	return false
}

var changelogCategory = regexp.MustCompile(`^[A-Z ]+:$`)

func changelogNotes(changelog string) []string {
	var notes []string
	inNotes := false
	for line := range strings.SplitSeq(changelog, "\n") {
		if strings.HasPrefix(line, "## ") || changelogCategory.MatchString(line) {
			inNotes = line == "NOTES:"
		}
		if inNotes && strings.HasPrefix(line, "* ") {
			notes = append(notes, strings.TrimPrefix(line, "* "))
		}
	}
	return notes
}

func hasDeprecationNote(notes []string, item schemadocs.SchemaDeprecation, version string) bool {
	for _, note := range notes {
		message, ok := strings.CutPrefix(note, item.Surface+": ")
		if !ok || !strings.Contains(strings.ToLower(message), "deprecat") || !strings.Contains(message, version) {
			continue
		}
		if item.Path == "" || strings.Contains(message, "`"+item.Path+"`") {
			return true
		}
	}
	return false
}
