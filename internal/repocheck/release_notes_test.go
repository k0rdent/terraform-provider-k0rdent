package repocheck

import (
	"os/exec"
	"testing"
)

func TestRegistryReleaseNotesMatchChangelog(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), "go", "run", "./internal/tools/docsections", "-check-release-notes")
	cmd.Dir = repoRoot(t)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("registry release notes must match CHANGELOG.md: %v\n%s", err, out)
	}
}
