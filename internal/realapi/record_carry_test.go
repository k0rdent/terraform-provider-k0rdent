package realapi

import (
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestChangedSinceTheRelease checks that uncommitted changes in the checkout
// count when deciding whether a release record still applies.
func TestChangedSinceTheRelease(t *testing.T) {
	t.Parallel()
	tree := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", tree, "-c", "user.name=test", "-c", "user.email=test@example.com",
			"-c", "commit.gpgsign=false", "-c", "tag.gpgsign=false", "-c", "core.hooksPath=/dev/null"}, args...)...)
		cmd.Env = withoutGitRepoEnv(cmd.Environ())
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v: %s", args[0], err, out)
		}
	}
	git("init", "-q")
	for _, name := range []string{"kept", "committed", "edited", "removed", "renamed"} {
		write(t, filepath.Join(tree, name), name+"\n")
	}
	git("add", "-A")
	git("commit", "-q", "-m", "First")
	git("tag", "light")
	git("tag", "-a", "annotated", "-m", "Annotated")
	write(t, filepath.Join(tree, "committed"), "changed\n")
	git("rm", "-q", "removed")
	git("mv", "renamed", "a new name")
	git("commit", "-q", "-a", "-m", "Second")
	write(t, filepath.Join(tree, "edited"), "changed\n")
	write(t, filepath.Join(tree, "untracked"), "new\n")

	trees, err := releaseTrees(tree)
	if err != nil {
		t.Fatal(err)
	}
	if len(trees) != 2 || trees["light"] == "" || trees["light"] != trees["annotated"] {
		t.Fatalf("trees of the tags: %v", trees)
	}
	got, err := changedSince(tree, trees["light"])
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(got)
	if want := []string{"a new name", "committed", "edited", "removed", "renamed", "untracked"}; !slices.Equal(got, want) {
		t.Errorf("changed: %q, want %q", got, want)
	}
	if _, err := changedSince(tree, strings.Repeat("0", 40)); err == nil {
		t.Error("a tree that isn't there compared as unchanged")
	}
}
