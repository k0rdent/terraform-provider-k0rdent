package repocheck

import (
	"strings"
	"testing"
)

func TestRegistryRemovalPathsMatchTheRemovedType(t *testing.T) {
	const name = "k0rdent_old"
	const entry = "resource/" + name
	const hclExample = "removed {\n  from = k0rdent_old.example\n  lifecycle {\n    destroy = false\n  }\n}"
	guide := "```hcl\n" + hclExample + "\n```\n"
	note := "* " + entry + ": Use this block before upgrading. `" + strings.ReplaceAll(hclExample, "\n", `\n`) + "`"
	if !guideDocumentsRemoval(t, guide, entry, "resource", name) || !changelogDocumentsRemoval(t, note, entry, "resource", name) {
		t.Error("the resource's state-preserving removed block should satisfy both documents")
	}
	if guideDocumentsRemoval(t, guide, "resource/k0rdent_other", "resource", "k0rdent_other") ||
		changelogDocumentsRemoval(t, note, "resource/k0rdent_other", "resource", "k0rdent_other") ||
		changelogDocumentsRemoval(t, strings.Replace(note, "k0rdent_old.example", "k0rdent_other.example", 1), entry, "resource", name) {
		t.Error("a removal path for another type must fail")
	}
	if guideDocumentsRemoval(t, strings.Replace(guide, "false", "true", 1), entry, "resource", name) ||
		changelogDocumentsRemoval(t, strings.Replace(note, "false", "true", 1), entry, "resource", name) {
		t.Error("a removal path that destroys the object must fail")
	}
	const fencedNote = "* " + entry + ": Use this block before upgrading.\n\n"
	fenced := "  ```hcl\n" + hclExample + "\n  ```\n"
	if !changelogDocumentsRemoval(t, fencedNote+fenced, entry, "resource", name) ||
		changelogDocumentsRemoval(t, fencedNote+"* resource/k0rdent_other: This entry has a block.\n\n"+fenced, entry, "resource", name) {
		t.Error("a fenced removed block should apply only to its own changelog entry")
	}

	const dataEntry = "data-source/" + name
	dataNote := "Terraform does not support `removed` blocks for data sources. Remove the `data` block and replace its references."
	dataGuide := "### `" + dataEntry + "`\n\n" + dataNote
	if !guideDocumentsRemoval(t, dataGuide, dataEntry, "data-source", name) ||
		!changelogDocumentsRemoval(t, "* "+dataEntry+": "+dataNote, dataEntry, "data-source", name) {
		t.Error("a scoped instruction to remove the data block should satisfy both documents")
	}
	if guideDocumentsRemoval(t, guide, dataEntry, "data-source", name) ||
		guideDocumentsRemoval(t, dataGuide, "data-source/k0rdent_other", "data-source", "k0rdent_other") {
		t.Error("a resource removed block or an unrelated data source section cannot document a data source removal")
	}
	if changelogDocumentsRemoval(t, "* "+dataEntry+": Use a `removed` block to remove the `data` block.", dataEntry, "data-source", name) {
		t.Error("a migration that tells users to use a removed block for a data source must fail")
	}
}

func TestRegistryRemovalRejectsNegatedOrInvalidNotes(t *testing.T) {
	const name = "k0rdent_old"
	const dataNote = "Terraform has no `removed` block for data sources, so do not delete the `data` block yet."
	const resourceNote = "Do not use a `removed` block with `destroy = false`."
	const removed = "`removed {\\nfrom = k0rdent_old.example\\nlifecycle { destroy = false }\\n}`"
	for _, tc := range []struct{ label, kind, note string }{
		{"negated data block", "data-source", dataNote},
		{"negated removed block", "resource", resourceNote},
		{"negated valid example", "resource", "Never use " + removed},
		{"negated with contraction", "data-source", strings.Replace(dataNote, "do not", "don't", 1)},
		{"prose without HCL", "resource", "Use a `removed` block with `destroy = false`."},
		{"invalid HCL", "resource", "Use " + strings.Replace(removed, "\\n}`", "`", 1)},
	} {
		t.Run(tc.label, func(t *testing.T) {
			entry := tc.kind + "/" + name
			if changelogDocumentsRemoval(t, "* "+entry+": "+tc.note, entry, tc.kind, name) {
				t.Errorf("changelog accepted %q", tc.note)
			}
			if tc.kind == "data-source" && guideDocumentsRemoval(t, "### `"+entry+"`\n\n"+tc.note, entry, tc.kind, name) {
				t.Errorf("upgrade guide accepted %q", tc.note)
			}
		})
	}
}

func TestRegistryRemovalAcceptsBreakingNoteForKindsWithoutState(t *testing.T) {
	const name = "k0rdent_old"
	for _, kind := range []string{"ephemeral-resource", "list-resource", "action"} {
		entry := kind + "/" + name
		if !changelogDocumentsRemoval(t, "* "+entry+": Remove this block from configuration.", entry, kind, name) {
			t.Errorf("missing removal note for %s", entry)
		}
		if changelogDocumentsRemoval(t, "* "+entry+": \n* "+kind+"/k0rdent_other: Remove this block from configuration.", entry, kind, name) {
			t.Errorf("accepted an empty removal note for %s", entry)
		}
	}
}
