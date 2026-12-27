package main

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testutil"
)

func TestMain(m *testing.M) {
	testutil.IsolateGitEnv()
	os.Exit(m.Run())
}

func TestArchiveBaseRejectsNonHexID(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte("#!/bin/sh\n[ \"$1\" = archive ]\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	id := strings.Repeat("g", 40)
	err := archiveBase(t.Context(), dir, id, t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "invalid Git object ID") {
		t.Fatalf("archiveBase(%q) = %v, want invalid Git object ID", id, err)
	}
}

func TestSizeReportCommands(t *testing.T) {
	t.Parallel()
	const source = "internal/provider/resource_widgets.go"
	const docs = "docs/resources/widgets.md"
	t.Run("weighted CRUD", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		writeGraphFixture(t, dir, docs, "widgets")
		writeGraphFixture(t, dir, source, "package provider\nfunc Create() {\n"+strings.Repeat("println(1)\n", 4007)+"}\n")
		out, err := runProviderlines(t, "-check", dir)
		if err != nil || !strings.Contains(out, "\nwarning: weighted CRUD total ") ||
			!strings.Contains(out, "\nwarning: weighted CRUD per resource ") {
			t.Fatalf("weighted CRUD report: exit error %v, want both warnings and success\n%s", err, out)
		}

		writeGraphFixture(t, dir, source, "package\n")
		out, err = runProviderlines(t, "-check", dir)
		if err == nil || !strings.Contains(out, "expected 'IDENT'") {
			t.Fatalf("malformed Go source: exit error %v, want a parse error\n%s", err, out)
		}
	})
	t.Run("code size", func(t *testing.T) {
		t.Parallel()
		const baseline = "ci/code-size.tsv"
		dir := t.TempDir()
		writeGraphFixture(t, dir, docs, "widgets")
		writeGraphFixture(t, dir, source, "package provider\n")
		writeGraphFixture(t, dir, "internal/k0rdent/sdk.go", "package k0rdent\nfunc First() {}\nfunc Second() {}\n")
		writeGraphFixture(t, dir, "go.mod", "module example.test/fixture\n\ngo 1.26.12\n")
		writeGraphFixture(t, dir, releaseManifest, graphFixtureRelease)
		writeGraphFixture(t, dir, sizeReasons, "")
		writeGraphFixture(t, dir, removedTests, "")
		writeGraphFixture(t, dir, baseline, "provider\tweighted-crud\t0.00\nsdk\tclient-lines\t0\nsdk\tfake-lines\t0\n")
		out, err := runProviderlines(t, "-ratchet", baseline, dir)
		if err != nil || !strings.Contains(out, "\nwarning: R1: SDK client lines measured ") {
			t.Fatalf("code-size report: exit error %v, want a warning and success\n%s", err, out)
		}

		writeGraphFixture(t, dir, baseline, "bad baseline\n")
		out, err = runProviderlines(t, "-ratchet", baseline, dir)
		if err == nil || !strings.Contains(out, "expected 3 nonempty tab-separated fields") {
			t.Fatalf("malformed code-size baseline: exit error %v, want a parse error\n%s", err, out)
		}
	})
}

func runProviderlines(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "go", append([]string{"run", "."}, args...)...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestMeasuresSharedCRUDFromSource(t *testing.T) {
	t.Parallel()
	tree := fstest.MapFS{
		"provider/resource_widgets.go": {Data: []byte(`package provider
// Read measures a shared call twice from the resource side.
func Read() {
	shared()
	shared()
}
`)},
		"provider/data_source_widgets.go":  {Data: []byte("package provider\nfunc Read() { shared() }\n")},
		"provider/shared.go":               {Data: []byte("package provider\nfunc shared() { client.Do() }\n")},
		"provider/literal.go":              {Data: []byte("package provider\nfunc example() string { return `client.Do()` }\n")},
		"provider/z_generated.go":          {Data: []byte("// Code generated for a test. DO NOT EDIT.\npackage provider\nfunc Open() {}\n")},
		"vendor/resource_excluded.go":      {Data: []byte("package provider\nfunc Open() {}\n")},
		"internal/tools/resource_audit.go": {Data: []byte("package audit\nfunc Read() {}\n")},
		"docs/resources/alpha.md":          {Data: []byte("alpha")},
		"docs/resources/beta.markdown":     {Data: []byte("beta")},
		"website/docs/r/legacy.md":         {Data: []byte("legacy")},
	}
	result, err := measure(tree)
	if err != nil {
		t.Fatal(err)
	}
	share := 2.0 / 3
	wantTotal := 5.0 + share
	wantTotal += share
	if result.Code != 13 || result.Comments != 1 || result.Managed != 2 || result.RawCRUD != 9 || result.WeightedCRUD != wantTotal || result.WeightedCRUDPerResource != wantTotal/2 {
		t.Fatalf("source census = %+v, want 13 code, 1 comment, 2 managed, 9 raw CRUD, weighted %#v", result, wantTotal)
	}
	for _, file := range result.Files {
		if file.Path == "provider/shared.go" {
			if file.RawCRUD != 2 || file.Share != (shares{2.0 / 3, 1.0 / 3, 0}) {
				t.Fatalf("shared.go = %+v, want two CRUD lines and a 2:1 resource share", file)
			}
			return
		}
	}
	t.Fatal("shared.go was skipped")
}

func TestManagedResourcesCountOnlyRegularPages(t *testing.T) {
	t.Parallel()
	tree := fstest.MapFS{
		"docs/resources/widgets.md":     {Data: []byte("widgets")},
		"docs/resources/guide.md":       {Mode: fs.ModeDir},
		"docs/resources/notes.txt":      {Data: []byte("notes")},
		"docs/resources/other.markdown": {Data: []byte("other")},
	}
	managed, err := managedResources(tree)
	if err != nil || managed != 2 {
		t.Fatalf("managed resources = %d, error %v, want two regular pages", managed, err)
	}
}

func TestUsesGroupedTextNamesAndPhysicalDeclarations(t *testing.T) {
	t.Parallel()
	file, err := classifyFile("apierr.go", []byte("package provider\n"+
		"type Envelope struct {\n Field int `tfsdk:\"field\"`\n}\n"+
		"var one = 1; var two = 2\n func Indented() {}\n"+
		"func Read() {}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if file.Code != 7 || file.RawCRUD != 4 {
		t.Fatalf("counts = %d code, %d CRUD, want 7 code and 4 CRUD", file.Code, file.RawCRUD)
	}
	if got := file.names; len(got) != 2 || got[0] != "one" || got[1] != "Read" {
		t.Fatalf("included names = %v, want [one Read]", got)
	}
}

func TestSDKCountSkipsGeneratedTestsAndSplitsFake(t *testing.T) {
	t.Parallel()
	tree := fstest.MapFS{
		"internal/k0rdent/client.go":               {Data: []byte("package k0rdent\n\n// comment\nvar n = 1 // comment\n")},
		"internal/k0rdent/fake/server.go":          {Data: []byte("package fake\nfunc serve() {\n\n}\n")},
		"internal/k0rdent/fake_test.go":            {Data: []byte("package k0rdent\nvar unused = 1\n")},
		"internal/k0rdent/fake/client.gen.go":      {Data: []byte("// Code generated by test. DO NOT EDIT.\npackage fake\n")},
		"internal/k0rdent/fakeother/subpackage.go": {Data: []byte("package fakeother\n")},
		"ci/tested-resource-attributes.tsv":        {Data: []byte("widget\tid\nwidget\tid\nwidget\tname\n")},
	}
	got, err := measure(tree)
	if err != nil {
		t.Fatal(err)
	}
	if got.SDKClientLines != 3 || got.SDKFakeLines != 3 || got.TestedAttributes != 2 {
		t.Errorf("client=%d fake=%d tested=%d, want 3, 3, 2", got.SDKClientLines, got.SDKFakeLines, got.TestedAttributes)
	}
}
