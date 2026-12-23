package repocheck

import (
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/tools/releasenotes"
)

var registryReleaseHeading = regexp.MustCompile(`(?m)^## (\d+)\.(\d+)\.\d+ \([^\n]+\)$`)
var registryGuideHeading = regexp.MustCompile(`(?m)^#{2,6} [^\n]+$`)
var deleteDataBlock = regexp.MustCompile("(?is)\\b(?:remove|delete|replace)\\b[^.!?]*\\b(?:the |each )?\x60?data\x60? (?:source )?block\\b")
var unsupportedRemovedBlock = regexp.MustCompile("(?i)(?:no|not support|doesn't support) \x60removed\x60 blocks?\\b|" +
	"\x60removed\x60 blocks? (?:do not|don't|cannot|can't|are not|aren't)\\b")
var negatedRemoval = regexp.MustCompile(`(?i)\b(?:do\s+not|don['’]t|never)\s+(?:remove|delete|replace|use)\b`)
var changelogSection = regexp.MustCompile(`(?m)^[A-Z][A-Z ]+:$`)
var changelogBullet = regexp.MustCompile(`(?m)^\* `)

func TestRegistryRemovalsHaveAnUpgradePath(t *testing.T) {
	root := repoRoot(t)
	changelog := requirePageText(t, root, "CHANGELOG.md")
	heading := registryReleaseHeading.FindStringSubmatchIndex(changelog)
	if heading == nil {
		t.Fatal("CHANGELOG.md has no current release heading")
	}
	current, older, ok := strings.Cut(changelog[heading[1]:], "\n## ")
	if !ok {
		t.Fatal("CHANGELOG.md has no release before the current section")
	}
	previous := releasenotes.Releases([]byte("## " + older))
	if len(previous) == 0 {
		t.Fatal("CHANGELOG.md has no dated release before the current section")
	}
	fixture := "internal/repocheck/testdata/registry-v" + previous[0] + ".txt"
	released := requirePageText(t, root, fixture, "providers schema -json")
	guidePath := fmt.Sprintf("docs/guides/upgrade-to-%s-%s.md", changelog[heading[2]:heading[3]], changelog[heading[4]:heading[5]])
	_, breaking, _ := strings.Cut(current, "\nBREAKING CHANGES:\n")
	if next := changelogSection.FindStringIndex(breaking); next != nil {
		breaking = breaking[:next[0]]
	}
	registered := map[string]bool{}
	for _, s := range surfaces() {
		registered[strings.ReplaceAll(s.Kind, " ", "-")+"/"+s.Name] = true
	}
	kinds := map[string]bool{}
	for _, entry := range strings.Split(released, "\n") {
		if entry == "" || strings.HasPrefix(entry, "#") {
			continue
		}
		kind, name, valid := strings.Cut(entry, "/")
		if !valid || !strings.HasPrefix(name, provider.ProviderTypeName+"_") {
			t.Fatalf("invalid registry entry %q in %s", entry, fixture)
		}
		switch kind {
		case "resource", "data-source", "ephemeral-resource", "list-resource", "action":
			kinds[kind] = true
		default:
			t.Fatalf("invalid registry kind %q in %s", kind, fixture)
		}
		if registered[entry] {
			continue
		}
		if !changelogDocumentsRemoval(t, breaking, entry, kind, name) {
			t.Errorf("%s from v%s is missing from the registry without a removal path in the current CHANGELOG.md BREAKING CHANGES", entry, previous[0])
		}
		if kind != "resource" && kind != "data-source" {
			continue
		}
		guide := requirePageText(t, root, guidePath)
		if !guideDocumentsRemoval(t, guide, entry, kind, name) {
			t.Errorf("%s from v%s is missing from the registry without a removal path in %s", entry, previous[0], guidePath)
		}
	}
	if len(kinds) == 0 {
		t.Fatalf("%s must include registry registrations", fixture)
	}
	if previous[0] == "0.1.0" {
		for _, kind := range []string{"resource", "data-source", "ephemeral-resource", "list-resource", "action"} {
			if !kinds[kind] {
				t.Errorf("%s must include %s registrations", fixture, kind)
			}
		}
	}
}

func changelogDocumentsRemoval(t *testing.T, breaking, entry, kind, name string) bool {
	t.Helper()
	for _, item := range changelogBullet.Split(breaking, -1)[1:] {
		note, ok := strings.CutPrefix(item, entry+": ")
		line, _, _ := strings.Cut(note, "\n")
		if !ok || strings.TrimSpace(line) == "" {
			continue
		}
		switch kind {
		case "data-source":
			return documentsDataBlockRemoval(note)
		case "resource":
			return changelogHasStatePreservingRemoval(t, note, line, name)
		case "ephemeral-resource", "list-resource", "action":
			return true
		}
	}
	return false
}

func documentsDataBlockRemoval(note string) bool {
	return !negatedRemoval.MatchString(note) && unsupportedRemovedBlock.MatchString(note) && deleteDataBlock.MatchString(note)
}

func guideDocumentsRemoval(t *testing.T, guide, entry, kind, name string) bool {
	t.Helper()
	if kind == "data-source" {
		// Terraform has no removed block for a data source. The scoped
		// instructions have to explain how to remove its configuration.
		headings := registryGuideHeading.FindAllStringIndex(guide, -1)
		for i, heading := range headings {
			if !strings.Contains(guide[heading[0]:heading[1]], "`"+entry+"`") {
				continue
			}
			end := len(guide)
			if i+1 < len(headings) {
				end = headings[i+1][0]
			}
			section := guide[heading[1]:end]
			return documentsDataBlockRemoval(section)
		}
		return false
	}
	return hasRemovedBlockExample(t, guide, name)
}
