package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func checkoutFixture(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q")
	for name, body := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	git("add", "--", ".")
	return dir
}

func TestOwnershipUsesFirstGitGlobMatch(t *testing.T) {
	dir := checkoutFixture(t, map[string]string{
		"src/special.go": "", "src/basic.go": "", "src/platform/linux/nested.go": "",
	})
	const products = "sdk src/special.go\nprovider src/*.go\nfake-api src/**\n"
	owners, err := ownership(dir, []byte(products))
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"src/special.go": "sdk", "src/basic.go": "provider", "src/platform/linux/nested.go": "fake-api",
	} {
		if got := owners[name]; got != want {
			t.Errorf("%s belongs to %q, want %q", name, got, want)
		}
	}
}

func TestOwnershipListsUnmatchedFiles(t *testing.T) {
	dir := checkoutFixture(t, map[string]string{"a.go": "", "b.go": "", "c.go": ""})
	_, err := ownership(dir, []byte("provider a.go\n"))
	if err == nil || !strings.Contains(err.Error(), "b.go\nc.go") {
		t.Fatalf("ownership error = %v, want both unowned files", err)
	}
}
