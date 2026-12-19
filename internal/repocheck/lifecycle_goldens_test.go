package repocheck

import (
	"bytes"
	"crypto/sha256"
	"encoding/csv"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLifecycleGoldenRefreshReasons(t *testing.T) {
	t.Parallel()
	const table = "ci/lifecycle-golden-refresh.tsv"
	const goldenDir = "internal/acceptance/testdata/lifecycle"

	reader := csv.NewReader(bytes.NewReader(readRepoFile(t, table)))
	reader.Comma = '\t'
	reader.Comment = '#'
	reader.FieldsPerRecord = 3
	rows, err := reader.ReadAll()
	if err != nil {
		t.Fatalf("%s: %v", table, err)
	}

	hashes := make(map[string]string)
	reasons := make(map[string]string)
	for _, row := range rows {
		path, hash, reason := row[0], row[1], strings.TrimSpace(row[2])
		if _, exists := hashes[path]; exists {
			t.Errorf("%s lists %s twice", table, path)
		}
		hashes[path] = hash
		if reason == "" {
			t.Errorf("%s has no reason", path)
		} else if other, exists := reasons[reason]; exists {
			t.Errorf("%s repeats the reason for %s", path, other)
		}
		reasons[reason] = path
	}

	root := repoRoot(t)
	previousPaths, commit := previousGoldenPaths(t, root, goldenDir)
	files, err := filepath.Glob(filepath.Join(root, goldenDir, "*.golden"))
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		path := goldenDir + "/" + filepath.Base(file)
		hash, recorded := hashes[path]
		current := readRepoFile(t, path)
		if !recorded {
			previous, existed := previousPaths[path]
			if !existed || bytes.Equal(current, []byte(gitIn(t, root, "show", commit+":"+previous))) {
				continue
			}
		}
		want := fmt.Sprintf("%x", sha256.Sum256(current))
		if hash != want {
			t.Errorf("%s SHA-256 = %q, want %s. Refresh the hash and explain the change in %s.", path, hash, want, table)
		}
	}
}

// The base covers edits to goldens that were originally added without a row.
// Git also identifies tracked renames, so a rename with edited bytes can be reviewed.
func previousGoldenPaths(t *testing.T, root, dir string) (map[string]string, string) {
	t.Helper()
	base := os.Getenv("LIFECYCLE_GOLDEN_BASE")
	if base == "" || base == strings.Repeat("0", 40) {
		base = "HEAD"
	}
	commit := strings.TrimSpace(gitIn(t, root, "rev-parse", "--verify", "--end-of-options", base+"^{commit}"))
	diff := gitIn(t, root, "diff", "--name-status", "-z", "--find-renames", "--diff-filter=MR", commit, "--", dir)
	previous := make(map[string]string)
	entries := strings.Split(strings.TrimSuffix(diff, "\x00"), "\x00")
	for len(entries) >= 2 {
		status, path := entries[0], entries[1]
		entries = entries[2:]
		if strings.HasPrefix(status, "R") {
			previous[entries[0]] = path
			entries = entries[1:]
		} else {
			previous[path] = path
		}
	}
	return previous, commit
}
