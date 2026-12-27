package provider

import (
	"regexp"
	"slices"
)

// releasedHeading matches a dated release heading in CHANGELOG.md in either
// style the file uses, Keep a Changelog's "## [0.3.0] - 2026-10-20" and
// HashiCorp's "## 1.0.0 (November 3, 2026)", and captures the version.
var releasedHeading = regexp.MustCompile(`(?m)^## (?:\[([0-9]+\.[0-9]+\.[0-9]+[^\]]*)\] - [0-9]{4}-[0-9]{2}-[0-9]{2}[ \t]*(?:,|\r?$)|` +
	`([0-9]+\.[0-9]+\.[0-9]+\S*) \([A-Z][a-z]+ [0-9]{1,2}, [0-9]{4}\))`)

// Releases is every release CHANGELOG.md records with a date, once each, in
// the file's order, which is newest first.
func Releases(changelog []byte) []string {
	var out []string
	for _, m := range releasedHeading.FindAllSubmatch(changelog, -1) {
		if v := string(m[1]) + string(m[2]); !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out
}
