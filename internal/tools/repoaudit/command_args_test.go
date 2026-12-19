package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestWorkflowAuditArguments(t *testing.T) {
	t.Parallel()
	want := []string{"--strict-collection", "--no-progress", "--offline", "--format=json", "."}
	if args, err := workflowAuditArgs([]string{"--offline", "--format=json"}); err != nil || !slices.Equal(args, want) {
		t.Fatalf("audit argv = %q, %v", args, err)
	}
	for _, option := range []string{"other.yml", "--config=other.yml", "--format=unknown"} {
		if _, err := workflowAuditArgs([]string{option}); err == nil {
			t.Errorf("accepted workflow scan option %q", option)
		}
	}
}

func TestProviderGosecPackageBoundaries(t *testing.T) {
	t.Parallel()
	a := auditSystem{root: t.TempDir()}
	pkg := filepath.Join(a.root, "internal", "provider")
	if args, err := a.gosecArgs(gosecProvider, []string{pkg}); err != nil || args[len(args)-1] != "."+string(filepath.Separator)+filepath.Join("internal", "provider") {
		t.Fatalf("provider scan argv = %q, %v", args, err)
	}
	if _, err := a.gosecArgs(gosecProvider, []string{"-exclude=G204"}); err == nil {
		t.Fatal("accepted a scanner option in place of a package")
	}
	outside := filepath.Join(t.TempDir(), "internal", "provider")
	if _, err := a.gosecArgs(gosecProvider, []string{outside}); err == nil {
		t.Fatalf("accepted absolute package path outside the scan root: %q", outside)
	}
	if args, err := a.gosecArgs(gosecReleaseAIX, nil); err != nil || args[len(args)-1] != "./internal/tools/release/..." {
		t.Fatalf("AIX scan argv = %q, %v", args, err)
	}
}

func TestGosecAIXScansCurrentReleaseWithoutABasePackage(t *testing.T) {
	root := t.TempDir()
	scanner := filepath.Join(root, "scanner")
	const script = `#!/bin/sh
test "$GOOS/$GOARCH/$CGO_ENABLED" = "aix/ppc64/0" || exit 2
test "$3" = "./internal/tools/release/..." || exit 2
: > scanned
printf '%s\n' '{"Golang errors":{},"Issues":[],"Stats":{"Files":1}}'
`
	if err := os.WriteFile(scanner, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "internal", "tools", "release"), 0o700); err != nil {
		t.Fatal(err)
	}
	// Close the executable fixture before parallel tests can fork.
	t.Parallel()
	var out bytes.Buffer
	a := auditSystem{root: root, stdout: &out, stderr: io.Discard}
	binary := installedAudit{name: gosecAudit, path: scanner}
	if code, err := a.gosecAIX(binary, auditSystem{root: t.TempDir()}); code != 0 || err != nil {
		t.Fatalf("AIX scan = %d, %v", code, err)
	}
	if _, err := os.Stat(filepath.Join(root, "scanned")); err != nil {
		t.Fatalf("AIX scanner was not invoked: %v", err)
	}
	if out.String() != "AIX release packages\n" {
		t.Fatalf("unexpected AIX scan output: %s", &out)
	}
}
