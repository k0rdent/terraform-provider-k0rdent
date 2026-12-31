package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestHardwareHelpersHaveProductOwners(t *testing.T) {
	t.Parallel()
	products, readErr := os.ReadFile("../../../ci/measure/products")
	if readErr != nil {
		t.Fatal(readErr)
	}
	dir := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, output)
		}
	}
	git("init", "-q")
	paths := []string{"internal/hardwareset/hardwareset.go", "internal/hardwareturn/hardwareturn.go", "internal/poolcapacity/poolcapacity.go"}
	for _, path := range paths {
		name := filepath.Join(dir, path)
		if err := os.MkdirAll(filepath.Dir(name), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		git("add", "--", path)
	}
	owners, err := ownership(dir, products)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		if owners[path] != "test-harness" {
			t.Errorf("%s belongs to %q, want test-harness", path, owners[path])
		}
	}
}
