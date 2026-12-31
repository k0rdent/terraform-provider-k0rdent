package main

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestGoldenCommitsMakeExplainsMissingBase(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("make"); err != nil {
		t.Skip("make is required to check the target")
	}
	makefile, err := filepath.Abs("../../../Makefile")
	if err != nil {
		t.Fatal(err)
	}
	repo := t.TempDir()
	repoGit(t, repo, "init", "-q")
	commitFiles(t, repo, "base without a remote", "main.go")
	cmd := exec.Command("make", "-f", makefile, "golden-commits-check", "GOLDEN_RANGE=", "GOLDEN_BASE=origin/main")
	cmd.Dir = repo
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("golden-commits-check passed without its base\n%s", out)
	}
	for _, want := range []string{"no common ancestor with origin/main", "Set GOLDEN_BASE", "set GOLDEN_RANGE"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("missing %q in output\n%s", want, out)
		}
	}
}
