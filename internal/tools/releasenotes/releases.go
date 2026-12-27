package releasenotes

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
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

// ReleasedMajor is the major version of the latest release CHANGELOG.md
// records, or 0 when it records none. A deprecation made now is removed in
// the major after it.
//
// The changelog rather than the binary's version, because the binary is
// "dev" everywhere but a release build, and the release pull request is what
// writes the dated heading, so this moves on the day a major ships.
func ReleasedMajor(changelog []byte) int {
	major := 0
	for _, v := range Releases(changelog) {
		if n, err := strconv.Atoi(strings.SplitN(v, ".", 2)[0]); err == nil && n > major {
			major = n
		}
	}
	return major
}
