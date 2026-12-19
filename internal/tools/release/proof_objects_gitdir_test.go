package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// A release gate reads the checkout it was given. An inherited GIT_DIR must
// not point it at another repository.
func TestReleaseGatesIgnoreGitDir(t *testing.T) {
	release, decoy := t.TempDir(), t.TempDir()
	for _, dir := range []string{release, decoy} {
		testGit(t, dir, "init", "-q")
		if err := os.WriteFile(filepath.Join(dir, "checkout"), []byte(dir), 0o600); err != nil {
			t.Fatal(err)
		}
		testGit(t, dir, "add", "checkout")
		testGit(t, dir, "commit", "-qm", "checkout")
	}
	testGit(t, release, "tag", "-a", "-m", "v1.0.0", "v1.0.0")
	testGit(t, decoy, "tag", "-a", "-m", "v1.0.0", "v1.0.0")
	want := testGit(t, release, "rev-parse", "HEAD^{tree}")
	wantCommit := testGit(t, release, "rev-parse", "HEAD")

	t.Setenv("GIT_DIR", filepath.Join(decoy, ".git"))
	cmd := exec.Command("git", "rev-parse", "--verify", "HEAD")
	cmd.Dir = release
	hardwareHead, err := hardwareGit(cmd)
	if err != nil || hardwareHead != wantCommit {
		t.Errorf("hardwareGit HEAD = %q, %v, want the release checkout's commit %q", hardwareHead, err, wantCommit)
	}
	got, err := releaseTree(release, "HEAD")
	if err != nil || got != want {
		t.Errorf("releaseTree = %q, %v, want the release checkout's tree %q", got, err, want)
	}
	commit, err := tagValidation{dir: release}.tagCommit("v1.0.0")
	if err != nil || commit != wantCommit {
		t.Errorf("tagCommit = %q, %v, want the release checkout's commit %q", commit, err, wantCommit)
	}
}
