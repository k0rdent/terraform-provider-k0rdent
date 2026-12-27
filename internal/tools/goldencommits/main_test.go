package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testutil"
)

func TestMain(m *testing.M) {
	testutil.IsolateGitEnv()
	os.Exit(m.Run())
}

func TestGoldenCommitsRejectsNonHexRevListOutput(t *testing.T) {
	dir := t.TempDir()
	bad := strings.Repeat("g", 40)
	script := "#!/bin/sh\n[ \"$1 $2\" = 'rev-list --end-of-options' ] || exit 1\nprintf '%s\\n' " + bad + "\n"
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	var stderr bytes.Buffer
	code := run(dir, []string{"main..HEAD"}, &bytes.Buffer{}, &stderr)
	if code != 2 || !strings.Contains(stderr.String(), "invalid Git object ID") {
		t.Fatalf("rev-list returned %q, got exit %d and stderr %q", bad, code, stderr.String())
	}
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
			mixed + "  golden with code", `golden: "` + golden + `"`,
			`code:   "internal/provider/cluster.go"`, "1 of 5 commits",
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
	for _, want := range []string{merge + "  merge with golden and code", `golden: "` + golden + `"`, `code:   "` + code + `"`} {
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

func TestGoldenCommitsHandlesRootCommit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		files      []string
		wantStatus int
	}{
		{name: "code only", files: []string{"main.go"}},
		{name: "mixed", files: []string{goldenDir + "create.golden", "internal/provider/cluster.go"}, wantStatus: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := t.TempDir()
			repoGit(t, repo, "init", "-q")
			commitFiles(t, repo, "root", tc.files...)
			var out, stderr bytes.Buffer
			if status := run(repo, []string{"HEAD"}, &out, &stderr); status != tc.wantStatus {
				t.Fatalf("exit = %d, want %d\nstdout: %s\nstderr: %s", status, tc.wantStatus, &out, &stderr)
			}
		})
	}
}

func TestGoldenCommitsChecksOnlyMergeResolutions(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		conflict   bool
		wantStatus int
	}{
		{name: "clean merge of separate commits"},
		{name: "merge resolution mixes code and golden", conflict: true, wantStatus: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := t.TempDir()
			repoGit(t, repo, "init", "-q")
			base := commitFiles(t, repo, "base", "main.go")
			if !tc.conflict {
				writeFixtureFile(t, repo, "internal/provider/cluster.go", "package p\n// side\n// middle\n// main\n")
				commitFiles(t, repo, "code seed")
				writeFixtureFile(t, repo, goldenDir+"create.golden", "side\nmiddle\nmain\n")
				commitFiles(t, repo, "golden seed")
			}
			main := strings.TrimSpace(repoGit(t, repo, "branch", "--show-current"))
			repoGit(t, repo, "checkout", "-qb", "side")
			if tc.conflict {
				commitFiles(t, repo, "side resolution", "main.go")
			} else {
				replaceFixtureFile(t, repo, "internal/provider/cluster.go", "// side", "// side one")
				commitFiles(t, repo, "side code one")
				replaceFixtureFile(t, repo, goldenDir+"create.golden", "side", "side one")
				commitFiles(t, repo, "side golden one")
			}
			repoGit(t, repo, "checkout", "-q", main)
			if tc.conflict {
				commitFiles(t, repo, "main resolution", "main.go")
			} else {
				replaceFixtureFile(t, repo, "internal/provider/cluster.go", "// main", "// main one")
				commitFiles(t, repo, "main code one")
				replaceFixtureFile(t, repo, goldenDir+"create.golden", "main", "main one")
				commitFiles(t, repo, "main golden one")
			}
			mergeOut, err := fixtureGit(repo, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
				"-c", "core.hooksPath=/dev/null", "merge", "--no-ff", "--no-edit", "--no-gpg-sign", "side")
			if err != nil && !tc.conflict {
				t.Fatalf("clean merge failed: %v\n%s", err, mergeOut)
			}
			if tc.conflict {
				if err == nil {
					t.Fatal("conflicting branches merged cleanly")
				}
				commitFiles(t, repo, "mixed resolution", "main.go", goldenDir+"create.golden", "internal/provider/cluster.go")
			} else if err != nil {
				t.Fatal(err)
			}
			var out, stderr bytes.Buffer
			if status := run(repo, []string{base + "..HEAD"}, &out, &stderr); status != tc.wantStatus {
				t.Fatalf("exit = %d, want %d\nstdout: %s\nstderr: %s", status, tc.wantStatus, &out, &stderr)
			}
		})
	}
}

func TestGoldenOctopus(t *testing.T) {
	t.Parallel()
	repo := t.TempDir()
	repoGit(t, repo, "init", "-q", "-b", "main")
	base := commitFiles(t, repo, "base", "main.go")
	repoGit(t, repo, "checkout", "-qb", "golden", base)
	commitFiles(t, repo, "golden alone", goldenDir+"create.golden")
	repoGit(t, repo, "checkout", "-qb", "code", base)
	commitFiles(t, repo, "provider change alone", "internal/provider/cluster.go")
	repoGit(t, repo, "checkout", "-q", "main")
	commitFiles(t, repo, "main change", "README.md")
	repoGit(t, repo, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
		"-c", "core.hooksPath=/dev/null", "merge", "--no-gpg-sign", "--no-edit", "golden", "code")
	if parents := strings.Fields(repoGit(t, repo, "rev-list", "--parents", "-n", "1", "HEAD")); len(parents) != 4 {
		t.Fatalf("merge has parents %v, want three", parents[1:])
	}
	var out, stderr bytes.Buffer
	if status := run(repo, []string{base + "..HEAD"}, &out, &stderr); status != 0 {
		t.Fatalf("clean octopus merge exited %d\n%s%s", status, &out, &stderr)
	}
	writeFixtureFile(t, repo, goldenDir+"resolution.golden", "merge-only change\n")
	writeFixtureFile(t, repo, "internal/provider/resolution.go", "package provider\n")
	repoGit(t, repo, "add", ".")
	repoGit(t, repo, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
		"-c", "core.hooksPath=/dev/null", "commit", "--no-gpg-sign", "--amend", "--no-edit")
	if status := run(repo, []string{base + "..HEAD"}, &out, &stderr); status != 1 {
		t.Fatalf("octopus merge with mixed edits exited %d, want 1\n%s%s", status, &out, &stderr)
	}
}

func TestGoldenCommitsRecognizesQuotedPaths(t *testing.T) {
	t.Parallel()
	repo := t.TempDir()
	repoGit(t, repo, "init", "-q")
	base := commitFiles(t, repo, "base", "main.go")
	golden := goldenDir + "résumé\nchange.golden"
	code := "internal/provider/résumé\x1bchange.go"
	commit := commitFiles(t, repo, "mixed with control characters in paths", golden, code)
	var out, stderr bytes.Buffer
	result := run(repo, []string{base + ".." + commit}, &out, &stderr)
	if result != 1 || strings.Contains(stderr.String(), golden) || strings.Contains(stderr.String(), code) ||
		!strings.Contains(stderr.String(), `golden: "`+goldenDir+`résumé\nchange.golden"`) ||
		!strings.Contains(stderr.String(), `code:   "internal/provider/résumé\x1bchange.go"`) {
		t.Fatalf("mixed changes should report both paths with control characters escaped, got exit %d and stderr %q", result, &stderr)
	}
}

func writeFixtureFile(t *testing.T, repo, name, body string) {
	t.Helper()
	path := filepath.Join(repo, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func replaceFixtureFile(t *testing.T, repo, name, old, replacement string) {
	t.Helper()
	path := filepath.Join(repo, name)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	writeFixtureFile(t, repo, name, strings.Replace(string(raw), old, replacement, 1))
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
	got, err := fixtureGit(repo, args...)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func fixtureGit(repo string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = repo
	raw, err := cmd.CombinedOutput()
	return string(raw), err
}
