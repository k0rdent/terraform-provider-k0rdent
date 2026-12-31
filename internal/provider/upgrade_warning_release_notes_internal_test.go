package provider

import (
	"os"
	"strings"
	"testing"
)

func TestRelease020NamesClusterTokenPlanWarnings(t *testing.T) {
	for _, path := range []string{"../../CHANGELOG.md", "../../docs/guides/release-notes.md"} {
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		_, release, found := strings.Cut(string(body), "## 0.2.0 ")
		if !found {
			t.Fatalf("%s has no 0.2.0 release section", path)
		}
		release, _, _ = strings.Cut(release, "\n## ")
		for _, warning := range []string{
			"The plan doesn't check the cluster's create token",
			"The cluster's create token tag will be written",
		} {
			if !strings.Contains(release, warning) {
				t.Errorf("%s omits %q from 0.2.0", path, warning)
			}
		}
	}
}
