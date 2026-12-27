package repocheck

import "testing"

func TestReleaseChecksBothRegisteredDocumentationSites(t *testing.T) {
	requirePageText(t, repoRoot(t), "RELEASE.md",
		"https://registry.terraform.io/providers/k0rdent/k0rdent/",
		"https://search.opentofu.org/provider/k0rdent/k0rdent/",
		"Select the exact provider tag", "release notes and the upgrade guide")
}
