package repocheck

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// What the pages owe a credential: no page builds or runs the
// provider from a fixed path under /tmp, which another user can create
// first, and none has a client secret typed on an export line, which goes
// into the shell's history. The real-API runs' own checks are in
// internal/realapi, and the demo's in internal/tools/demo.
func TestCredentialsStayOutOfThePagesHistory(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	for _, doc := range []string{"walkthrough.md", "walkthrough-hardware.md", "walkthrough-api.md"} {
		body, err := os.ReadFile(filepath.Join(root, "docs", doc)) //nolint:gosec // the repository's own page
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(body), "/tmp/") {
			t.Errorf("docs/%s builds or runs the provider from a fixed path in /tmp", doc)
		}
	}
	typed := regexp.MustCompile(`export K0RDENT_CLIENT_SECRET=['<.]`)
	for _, doc := range []string{"README.md", "TESTING.md", "docs/index.md", "docs/guides/authentication.md",
		"templates/guides/authentication.md.tmpl", "examples/provider/provider.tf"} {
		body, err := os.ReadFile(filepath.Join(root, doc)) //nolint:gosec // the repository's own page
		if err != nil {
			t.Fatal(err)
		}
		if typed.Match(body) {
			t.Errorf("%s has the client secret typed on the command line", doc)
		}
	}
}
