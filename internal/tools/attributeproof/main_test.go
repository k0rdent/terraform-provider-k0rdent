package main

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadFieldsAcceptsLFCRLFAndAbsoluteInTreePaths(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	const lf = "k0rdent_project\tid\nk0rdent_project\tregion\n"
	if err := os.WriteFile("lf.tsv", []byte(lf), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("crlf.tsv", []byte(strings.ReplaceAll(lf, "\n", "\r\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	repo, err := os.OpenRoot(".")
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	want, err := readFields(repo, "lf.tsv")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"crlf.tsv", filepath.Join(dir, "lf.tsv")} {
		got, err := readFields(repo, path)
		if err != nil {
			t.Errorf("readFields(%q): %v", path, err)
			continue
		}
		if !maps.Equal(got, want) {
			t.Errorf("readFields(%q) = %v, want %v", path, got, want)
		}
	}
	outside := filepath.Join(t.TempDir(), "outside.tsv")
	if err := os.WriteFile(outside, []byte(lf), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readFields(repo, outside); err == nil {
		t.Error("an absolute path outside the checkout was accepted")
	}
	if err := compareFields(want, want, want); err != nil {
		t.Fatalf("equivalent LF and CRLF records reported changes: %v", err)
	}
}

func TestAttributeRecordDoesNotCountAnUntestedField(t *testing.T) {
	t.Parallel()
	exercised := field{"k0rdent_project", "id"}
	untested := field{"k0rdent_project", "scorecard_padding"}
	observed := map[field]bool{exercised: true}
	documented := map[field]bool{exercised: true, untested: true}

	if err := compareFields(documented, observed, observed); err != nil {
		t.Fatal(err)
	}
	if err := compareFields(documented, observed, documented); err == nil ||
		!strings.Contains(err.Error(), "no longer checked") {
		t.Fatalf("claiming credit for the untested field gave %v", err)
	}
	if err := compareFields(documented, documented, observed); err != nil {
		t.Fatalf("adding a checked field gave %v", err)
	}
	if err := compareFields(observed, documented, documented); err == nil ||
		!strings.Contains(err.Error(), "lack a documented managed schema") {
		t.Fatalf("claiming credit for a missing schema field gave %v", err)
	}
}
