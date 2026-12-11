package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testutil"
)

func TestMain(m *testing.M) {
	testutil.IsolateGitEnv()
	os.Exit(m.Run())
}

func TestGoldenCommits(t *testing.T) {
	t.Parallel()
	repo := t.TempDir()
	repoGit(t, repo, "init", "-q")
	base := commitFiles(t, repo, "base without goldens", "main.go")
	golden := goldenDir + "create.golden"
	commitFiles(t, repo, "golden alone", golden)
	commitFiles(t, repo, "golden with its test", golden, "internal/acceptance/lifecycle_test.go")
	clean := commitFiles(t, repo, "code alone", "internal/provider/cluster.go")
	mixed := commitFiles(t, repo, "golden with code", golden, "internal/provider/cluster.go")
	end := commitFiles(t, repo, "code after", "internal/provider/cluster.go")

	tests := []struct {
		name   string
		args   []string
		status int
		stdout string
		stderr []string
	}{
		{name: "separate changes", args: []string{base + ".." + clean}, stdout: "none of 3 commits"},
		{name: "mixed changes", args: []string{base + ".." + end}, status: 1, stderr: []string{
			mixed + "  golden with code", "golden: " + golden,
			"code:   internal/provider/cluster.go", "1 of 5 commits",
		}},
		{name: "empty range", args: []string{end + ".." + end}, stdout: "none of 0 commits"},
		{name: "missing range", status: 2, stderr: []string{"usage:"}},
		{name: "invalid revision", args: []string{"no-such-commit..HEAD"}, status: 2, stderr: []string{"git rev-list"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var out, stderr bytes.Buffer
			if status := run(repo, tc.args, &out, &stderr); status != tc.status {
				t.Fatalf("exit = %d, want %d\nstdout: %s\nstderr: %s", status, tc.status, &out, &stderr)
			}
			if !strings.Contains(out.String(), tc.stdout) {
				t.Errorf("stdout = %s, want %s", &out, tc.stdout)
			}
			for _, want := range tc.stderr {
				if !strings.Contains(stderr.String(), want) {
					t.Errorf("stderr = %s, want %s", &stderr, want)
				}
			}
		})
	}
}

func TestGoldenCommitsRefusesMixedChangesInMergeCommit(t *testing.T) {
	repo := t.TempDir()
	repoGit(t, repo, "init", "-q")
	base := commitFiles(t, repo, "base", "main.go")
	repoGit(t, repo, "checkout", "-q", "-b", "side")
	commitFiles(t, repo, "side branch", "side.txt")
	repoGit(t, repo, "checkout", "-q", "-")
	commitFiles(t, repo, "main branch", "main.txt")
	repoGit(t, repo, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
		"merge", "-q", "--no-ff", "--no-commit", "side")
	golden := goldenDir + "merge.golden"
	code := "internal/provider/merge.go"
	merge := commitFiles(t, repo, "merge with golden and code", golden, code)
	if parents := strings.Fields(repoGit(t, repo, "rev-list", "--parents", "-n", "1", merge)); len(parents) != 3 {
		t.Fatalf("merge has parents %v, want two", parents[1:])
	}

	var out, stderr bytes.Buffer
	if status := run(repo, []string{base + ".." + merge}, &out, &stderr); status != 1 {
		t.Fatalf("exit = %d, want 1\nstdout: %s\nstderr: %s", status, &out, &stderr)
	}
	for _, want := range []string{merge + "  merge with golden and code", "golden: " + golden, "code:   " + code} {
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("stderr = %s, want %s", &stderr, want)
		}
	}
}

func TestGoldenCommitsSkipsPullRequestCheckoutMerge(t *testing.T) {
	repo := t.TempDir()
	repoGit(t, repo, "init", "-q")
	base := commitFiles(t, repo, "base", "main.go")
	repoGit(t, repo, "checkout", "-q", "-b", "pr")
	commitFiles(t, repo, "golden alone", goldenDir+"separate.golden")
	commitFiles(t, repo, "code alone", "internal/provider/separate.go")
	repoGit(t, repo, "checkout", "-q", "-")
	repoGit(t, repo, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
		"-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null",
		"merge", "-q", "--no-ff", "--no-gpg-sign", "-m", "CI checkout merge", "pr")
	merge := strings.TrimSpace(repoGit(t, repo, "rev-parse", "HEAD"))
	t.Setenv("GITHUB_EVENT_NAME", "pull_request")
	t.Setenv("GITHUB_SHA", merge)

	var out, stderr bytes.Buffer
	if status := run(repo, []string{base + ".." + merge}, &out, &stderr); status != 0 {
		t.Fatalf("exit = %d, want 0\nstdout: %s\nstderr: %s", status, &out, &stderr)
	}
	if !strings.Contains(out.String(), "none of 2 commits") {
		t.Fatalf("stdout = %s, want only the two pull request commits to be counted", &out)
	}
}

func TestGoldenCommitsRecognizesQuotedPaths(t *testing.T) {
	t.Parallel()
	repo := t.TempDir()
	repoGit(t, repo, "init", "-q")
	base := commitFiles(t, repo, "base", "main.go")
	golden := goldenDir + "résumé.golden"
	code := "internal/provider/résumé.go"
	commit := commitFiles(t, repo, "mixed with non-ASCII paths", golden, code)
	var out, stderr bytes.Buffer
	result := run(repo, []string{base + ".." + commit}, &out, &stderr)
	if result != 1 || !strings.Contains(stderr.String(), golden) || !strings.Contains(stderr.String(), code) {
		t.Fatalf("mixed non-ASCII filenames must be refused, got exit %d\n%s\n%s", result, &out, &stderr)
	}
}

func commitFiles(t *testing.T, repo, message string, files ...string) string {
	t.Helper()
	for _, name := range files {
		path := filepath.Join(repo, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(message+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	repoGit(t, repo, "add", "--all")
	repoGit(t, repo, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
		"-c", "core.hooksPath=/dev/null", "commit", "--no-gpg-sign", "-qm", message)
	return strings.TrimSpace(repoGit(t, repo, "rev-parse", "HEAD"))
}

func repoGit(t *testing.T, repo string, args ...string) string {
	t.Helper()
	got, err := git(repo, args...)
	if err != nil {
		t.Fatal(err)
	}
	return got
}
