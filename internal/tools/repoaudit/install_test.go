package main

import (
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestZizmorDownloadUsesPublishedAssetName(t *testing.T) {
	pin, err := pinnedArchive(workflowAuditTool)
	if err != nil {
		t.Fatal(err)
	}
	const release = "https://github.com/zizmorcore/zizmor/releases/download/v1.33.1/"
	asset := "zizmor-" + strings.TrimPrefix(pin.filename, "zizmor-1.33.1-")
	want := release + asset
	if pin.url != want {
		t.Fatalf("zizmor download URL = %q, want %q", pin.url, want)
	}
}

func TestCacheAcceptsOnlyThePinnedDownload(t *testing.T) {
	const content = "pinned archive fixture"
	pin := auditArchive{
		url: "https://unused.invalid/fixture.tar.gz", filename: "fixture.tar.gz",
		sha: fmt.Sprintf("%x", sha256.Sum256([]byte(content))),
	}
	tools := t.TempDir()
	curl := `#!/bin/sh
[ "$1" = "-fsSL" ] && [ "$2" = "--retry" ] && [ "$3" = 3 ] && [ "$4" = "-o" ] && [ "$6" = "--" ] || exit 2
printf '%s' "$REPOAUDIT_ARCHIVE_FIXTURE" > "$5"
`
	if err := os.WriteFile(filepath.Join(tools, "curl"), []byte(curl), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", tools+string(os.PathListSeparator)+os.Getenv("PATH"))
	sys := auditSystem{root: t.TempDir(), temp: t.TempDir(), stdout: io.Discard, stderr: io.Discard}

	t.Run("changed download", func(t *testing.T) {
		t.Setenv("REPOAUDIT_ARCHIVE_FIXTURE", "different fixture")
		cache := fixtureToolCache(t, sys, t.TempDir())
		_, err := sys.verifiedArchive(pin, cache)
		if err == nil || !strings.Contains(err.Error(), "has checksum") {
			t.Fatalf("expected a checksum refusal, got %v", err)
		}
		if _, err := cache.Stat(pin.filename); !os.IsNotExist(err) {
			t.Fatalf("changed download created its cache entry: %v", err)
		}
	})
	t.Run("verified download", func(t *testing.T) {
		t.Setenv("REPOAUDIT_ARCHIVE_FIXTURE", content)
		cache := fixtureToolCache(t, sys, filepath.Join(t.TempDir(), "cache"))
		download, err := sys.verifiedArchive(pin, cache)
		if err != nil || string(download) != content {
			t.Fatalf("verified download was refused: %q, %v", download, err)
		}
		t.Setenv("REPOAUDIT_ARCHIVE_FIXTURE", "this must not be fetched")
		cached, err := sys.verifiedArchive(pin, cache)
		if err != nil || string(cached) != content {
			t.Fatalf("verified cache wasn't reused: %q, %v", cached, err)
		}
	})
}

func TestCacheRejectsArchiveOutsideItsDirectory(t *testing.T) {
	const content = "pinned archive outside the tool cache"
	pin := auditArchive{filename: "fixture.tar.gz", sha: fmt.Sprintf("%x", sha256.Sum256([]byte(content)))}
	outside := filepath.Join(t.TempDir(), pin.filename)
	if err := os.WriteFile(outside, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	directory := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(directory, pin.filename)); err != nil {
		t.Fatal(err)
	}
	sys := auditSystem{root: t.TempDir(), temp: t.TempDir(), stdout: io.Discard, stderr: io.Discard}
	cache := fixtureToolCache(t, sys, directory)
	if _, err := sys.verifiedArchive(pin, cache); err == nil {
		t.Fatal("a cache entry outside the tool cache directory was accepted")
	}
}

func TestToolCacheUsesDefaultAndExplicitLocations(t *testing.T) {
	sys := auditSystem{root: t.TempDir()}
	external := filepath.Join(t.TempDir(), "tool-cache")
	for _, tc := range []struct {
		name, override, want string
	}{
		{"default", "", filepath.Join(sys.root, ".tools", "bin")},
		{"relative", "tool-cache", filepath.Join(sys.root, "tool-cache")},
		{"absolute", external, external},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cache := fixtureToolCache(t, sys, tc.override)
			got, err := os.Stat(cache.Name())
			if err != nil {
				t.Fatal(err)
			}
			want, err := os.Stat(tc.want)
			if err != nil || !os.SameFile(got, want) {
				t.Fatalf("tool cache is %q, want %q, stat error %v", cache.Name(), tc.want, err)
			}
		})
	}
}

func TestDefaultToolCacheStaysInTheRepository(t *testing.T) {
	t.Setenv("TOOLS_BIN", "")
	sys := auditSystem{root: t.TempDir()}
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(sys.root, ".tools")); err != nil {
		t.Fatal(err)
	}
	if cache, err := sys.openCache(); err == nil {
		cache.Close()
		t.Fatal("the default cache resolved outside the repository")
	}
	if _, err := os.Stat(filepath.Join(outside, "bin")); !os.IsNotExist(err) {
		t.Fatalf("the escaping cache changed the outside directory: %v", err)
	}
}

func fixtureToolCache(t *testing.T, sys auditSystem, directory string) *os.Root {
	t.Helper()
	t.Setenv("TOOLS_BIN", directory)
	root, err := sys.openCache()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := root.Close(); err != nil {
			t.Error(err)
		}
	})
	return root
}

func TestSecretRangeResolvesGitCommitRefs(t *testing.T) {
	root := t.TempDir()
	auditFixtureGit(t, root, "init", "-q", "-b", "main")
	auditFixtureGit(t, root, "commit", "--allow-empty", "-qm", "base fixture")
	base := auditFixtureGit(t, root, "rev-parse", "HEAD")
	auditFixtureGit(t, root, "tag", "-am", "base release", "base-fixture")
	auditFixtureGit(t, root, "commit", "--allow-empty", "-qm", "head fixture")
	head := auditFixtureGit(t, root, "rev-parse", "HEAD")
	sys := auditSystem{root: root}

	for _, tc := range []struct {
		input, want string
	}{
		{"base-fixture..HEAD", base + ".." + head},
		{"refs/heads/main~1..HEAD^0", base + ".." + head},
		{"base-fixture...HEAD", base + "..." + head},
		{"base-fixture..", base + ".." + head},
		{"..base-fixture", head + ".." + base},
	} {
		t.Run(tc.input, func(t *testing.T) {
			got, err := sys.secretArgs([]string{"--range", tc.input})
			want := []string{"git", "--log-opts=" + tc.want, "."}
			if err != nil || !slices.Equal(got, want) {
				t.Fatalf("secret range arguments = %v, %v, want %v", got, err, want)
			}
		})
	}
}

func TestSecretRangeRejectsInputsThatDoNotNameTwoCommits(t *testing.T) {
	root := t.TempDir()
	auditFixtureGit(t, root, "init", "-q", "-b", "main")
	auditFixtureGit(t, root, "commit", "--allow-empty", "-qm", "fixture")
	sys := auditSystem{root: root}

	for _, tc := range []struct {
		name string
		args []string
	}{
		{"missing_separator", []string{"--range", "HEAD"}},
		{"unknown_ref", []string{"--range", "absent-ref..HEAD"}},
		{"option_like_ref", []string{"--range", "--fixture-option..HEAD"}},
		{"extra_argument", []string{"--range", "HEAD..HEAD", "extra"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := sys.secretArgs(tc.args); err == nil {
				t.Fatalf("invalid range produced scanner arguments: %v", got)
			}
		})
	}
}

func auditFixtureGit(t *testing.T, root string, args ...string) string {
	t.Helper()
	config := []string{"-c", "user.name=Fixture", "-c", "user.email=fixture@localhost", "-c", "commit.gpgsign=false", "-c", "tag.gpgsign=false"}
	cmd := exec.CommandContext(t.Context(), "git", append(config, args...)...)
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_COUNT=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}
