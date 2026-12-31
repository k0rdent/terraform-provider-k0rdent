package main

import (
	"errors"
	"io/fs"
	"os"
	"testing"
	"testing/fstest"
)

func TestPublishGeneratedDocsKeepsStaticGuides(t *testing.T) {
	t.Parallel()
	const staticPage = "guides/known-limitations.md"
	const stalePage = "guides/stale.md"
	dir := t.TempDir()
	source := fstest.MapFS{stalePage: {Data: []byte("stale")}}
	for _, guide := range staticGuides {
		source["guides/"+guide] = &fstest.MapFile{Data: []byte("authored")}
	}
	if err := os.CopyFS(dir, source); err != nil {
		t.Fatal(err)
	}
	rendered := fstest.MapFS{
		"index.md":            {Data: []byte("index")},
		"guides/generated.md": {Data: []byte("generated")},
		staticPage:            {Data: []byte("would overwrite the authored guide")},
	}
	if err := publishGeneratedDocs(dir, rendered); err == nil {
		t.Fatal("accepted a template for the static guide")
	}
	delete(rendered, staticPage)
	if err := publishGeneratedDocs(dir, rendered); err != nil {
		t.Fatal(err)
	}
	docs := os.DirFS(dir)
	for page, want := range map[string]string{staticPage: "authored", "guides/generated.md": "generated"} {
		got, err := fs.ReadFile(docs, page)
		if err != nil || string(got) != want {
			t.Errorf("%s = %q, %v, want %q", page, got, err, want)
		}
	}
	if _, err := fs.Stat(docs, stalePage); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("stale generated guide remains: %v", err)
	}
}
