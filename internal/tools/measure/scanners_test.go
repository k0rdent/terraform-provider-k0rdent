package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestGosecLoadsWidePackage(t *testing.T) {
	t.Parallel()
	tree, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	fixture := t.TempDir()
	writeGosecFixture(t, fixture, "go.mod", "module example.com/wide\n")
	const count = 100
	for i := range count {
		// These names exceed the old 16,383-character batch even in a short checkout.
		name := fmt.Sprintf("file_%03d_%s.go", i, strings.Repeat("wide_file_", 17))
		src := "package wide\nvar _ = shared{}\n"
		switch i {
		case 0:
			src = "package wide\ntype shared struct{}\n"
		case count - 1:
			// Only the final file imports net/url. Its metadata must survive batching.
			src = "package wide\nimport \"net/url\"\nvar _ = url.URL{}\n"
		}
		writeGosecFixture(t, fixture, name, src)
	}

	s := (method{}).sourceScanners()[0]
	s.parse = func(raw []byte) ([]string, error) {
		var report struct{ Stats struct{ Files int } }
		if decodeErr := json.Unmarshal(raw, &report); decodeErr != nil {
			return nil, decodeErr
		}
		if report.Stats.Files != count {
			return nil, fmt.Errorf("gosec scanned %d files, want %d", report.Stats.Files, count)
		}
		return gosecFindings(raw)
	}
	binary, _, err := s.install(tree, t.TempDir(), runtime.Version())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.scanSource(fixture, binary, runtime.Version()); err != nil {
		t.Fatal(err)
	}
	t.Logf("gosec analyzed all %d files", count)
}

func writeGosecFixture(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}
