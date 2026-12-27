package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// runUnderTestRoot makes a private directory, points TMPDIR at it so every
// t.TempDir lands inside, and has the Cargo path checks stop there. The
// fixtures then pass or fail on what the tests make, not on the host's temp
// directory: with TMPDIR unset on Linux, as on GitHub's runners, or set under
// /tmp on macOS, that's a 1777 /tmp, which the checks refuse.
func runUnderTestRoot(m *testing.M) int {
	made, err := os.MkdirTemp("", "repoaudit-test.")
	if err != nil {
		fmt.Fprintf(os.Stderr, "couldn't make a private root for the test fixtures: %v\n", err)
		return 1
	}
	defer func() { _ = os.RemoveAll(made) }()
	root, err := filepath.EvalSymlinks(made)
	if err == nil {
		err = os.Setenv("TMPDIR", root)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "couldn't make a private root for the test fixtures: %v\n", err)
		return 1
	}
	keepLookupDir = func(dir string) bool { return !above(dir, root) }
	return m.Run()
}

// above says whether dir is a directory strictly above root.
func above(dir, root string) bool {
	return dir != root && strings.HasPrefix(root, strings.TrimSuffix(dir, "/")+"/")
}

// With keepLookupDir left as it is outside the tests, the walk goes up to /
// and refuses a 0777 parent and a shared temp directory.
func TestCargoPathWalkWithoutTheTestRootRefusesSharedParents(t *testing.T) {
	parent := mkdirs(t, privateCargoCache(t), "parent")
	cacheDir := mkdirs(t, parent, "cache")
	if err := os.Chmod(parent, 0o777); err != nil {
		t.Fatal(err)
	}
	keep := keepLookupDir
	keepLookupDir = func(string) bool { return true }
	t.Cleanup(func() { keepLookupDir = keep })

	dirs, err := lookupPath(cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(dirs, "/") {
		t.Fatalf("lookupPath(%s) = %q, want it to reach /", cacheDir, dirs)
	}

	err = refuseOtherUserWritableCargoPaths(cacheDir)
	assertCacheRefusal(t, err, parent+" is writable by its group and other users (mode 0777)", "")

	shared, err := filepath.EvalSymlinks("/tmp")
	if err != nil {
		t.Skipf("no /tmp to check: %v", err)
	}
	info, err := os.Stat(shared)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSticky == 0 || info.Mode().Perm() != 0o777 {
		t.Skipf("%s is %v, not a shared 1777 directory", shared, info.Mode())
	}
	err = refuseOtherUserWritableCargoPaths(shared)
	assertCacheRefusal(t, err, shared+" is writable by its group and other users (mode 0777)", "")
}
