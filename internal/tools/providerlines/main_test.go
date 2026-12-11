package main

import (
	"io/fs"
	"testing"
	"testing/fstest"
)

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
	if got := file.names; len(got) != 4 || got[0] != "Field" || got[1] != "Envelope" || got[2] != "one" || got[3] != "Read" {
		t.Fatalf("included names = %v, want [Field Envelope one Read]", got)
	}
}
