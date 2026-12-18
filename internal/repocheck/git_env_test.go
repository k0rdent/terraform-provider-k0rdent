package repocheck

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testutil"
)

func TestMain(m *testing.M) {
	index, hasIndex := os.LookupEnv("GIT_INDEX_FILE")
	testutil.IsolateGitEnv()
	if hasIndex {
		_ = os.Setenv("GIT_INDEX_FILE", index)
	}
	os.Exit(m.Run())
}

func TestScratchRepositoriesIgnoreInheritedGitDir(t *testing.T) {
	decoy := t.TempDir()
	decoyGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = decoy
		cmd.Env = testutil.GitEnv()
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("decoy git %s: %v: %s", strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out))
	}
	decoyGit("init", "-q")
	decoyGit("config", "core.bare", "false")
	decoyGit("-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false",
		"commit", "--allow-empty", "-qm", "decoy")
	before := decoyGit("rev-parse", "HEAD")

	t.Setenv("GIT_DIR", filepath.Join(decoy, ".git"))
	scratch := hygieneRepo(t, map[string]string{})
	gitIn(t, scratch, "config", "core.bare", "true")

	if got := decoyGit("config", "--get", "core.bare"); got != "false" {
		t.Errorf("decoy core.bare = %q, want false", got)
	}
	if got := decoyGit("rev-parse", "HEAD"); got != before {
		t.Errorf("decoy HEAD changed from %s to %s", before, got)
	}
}
