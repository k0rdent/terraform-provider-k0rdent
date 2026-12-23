package main

import (
	"fmt"
	"io/fs"
	"regexp"
	"strings"
)

var firstReleaseHeading = regexp.MustCompile(`(?m)^## (?:\[Unreleased\]|\[?[0-9]+\.[0-9]+\.[0-9]+)`)

// The changelog tool bolds the New labels. Publish the same text in plain type.
var releaseFeatureLabel = regexp.MustCompile(`(?m)^\* \*\*(New [A-Za-z ]+:)\*\* `)

var releasePullRequest = regexp.MustCompile(` \(\[#[0-9]+\]\(https://github\.com/k0rdent/terraform-provider-k0rdent/pull/[0-9]+\)\)`)

var unreleasedHeading = regexp.MustCompile(`(?m)^## (?:\[Unreleased\]|[0-9]+\.[0-9]+\.[0-9]+ \(Unreleased\))\r?$`)

func releaseNotesBody(changelog string) (string, error) {
	heading := firstReleaseHeading.FindStringIndex(changelog)
	if heading == nil {
		return "", fmt.Errorf("CHANGELOG.md has no version sections")
	}
	body, _, _ := strings.Cut(changelog[heading[0]:], "\n## Release procedure\n")
	if !unreleasedHeading.MatchString(body) {
		return "", fmt.Errorf("CHANGELOG.md needs an Unreleased section")
	}
	body = releasePullRequest.ReplaceAllString(body, "")
	return "# Release notes\n\n" + releaseFeatureLabel.ReplaceAllString(strings.TrimRight(body, "\n"), "* $1 ") + "\n", nil
}

func checkReleaseNotes(dir string, links registryLinks) error {
	want, err := releaseNotesGuide.render(links)
	if err != nil {
		return err
	}
	got, err := fs.ReadFile(links.docs, releaseNotesGuide.page())
	if err != nil || string(got) != want {
		return fmt.Errorf("%s/%s is out of date with CHANGELOG.md; run make docs", dir, releaseNotesGuide.page())
	}
	return nil
}
