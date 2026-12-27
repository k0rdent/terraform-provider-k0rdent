package main

import (
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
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
[ "$1" = "-fsSL" ] && [ "$2" = "--retry" ] && [ "$3" = 3 ] && [ "$4" = "-o" ] || exit 2
printf '%s' "$REPOAUDIT_ARCHIVE_FIXTURE" > "$5"
`
	if err := os.WriteFile(filepath.Join(tools, "curl"), []byte(curl), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", tools+string(os.PathListSeparator)+os.Getenv("PATH"))
	sys := auditSystem{root: t.TempDir(), temp: t.TempDir(), stdout: io.Discard, stderr: io.Discard}

	t.Run("changed download", func(t *testing.T) {
		t.Setenv("REPOAUDIT_ARCHIVE_FIXTURE", "different fixture")
		cache := filepath.Join(t.TempDir(), pin.filename)
		_, err := sys.verifiedArchive(pin, cache, filepath.Join(sys.temp, pin.filename))
		if err == nil || !strings.Contains(err.Error(), "has checksum") {
			t.Fatalf("expected a checksum refusal, got %v", err)
		}
		if _, err := os.Stat(cache); !os.IsNotExist(err) {
			t.Fatalf("changed download created its cache entry: %v", err)
		}
	})
	t.Run("verified download", func(t *testing.T) {
		t.Setenv("REPOAUDIT_ARCHIVE_FIXTURE", content)
		cache := filepath.Join(t.TempDir(), "cache", pin.filename)
		download, err := sys.verifiedArchive(pin, cache, filepath.Join(sys.temp, pin.filename))
		if err != nil || string(download) != content {
			t.Fatalf("verified download was refused: %q, %v", download, err)
		}
		t.Setenv("REPOAUDIT_ARCHIVE_FIXTURE", "this must not be fetched")
		cached, err := sys.verifiedArchive(pin, cache, filepath.Join(sys.temp, pin.filename))
		if err != nil || string(cached) != content {
			t.Fatalf("verified cache wasn't reused: %q, %v", cached, err)
		}
	})
}
