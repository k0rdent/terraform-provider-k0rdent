package main

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

type registryGuide struct {
	source, slug, category, description string
}

var releaseNotesGuide = registryGuide{"CHANGELOG.md", "release-notes", "Releases", "Read the changes in each provider release and the upcoming version."}

var registryGuides = []registryGuide{
	releaseNotesGuide,
	{"docs/public-compatibility.md", "compatibility", "Releases", "Check deprecations and migrate before upgrading the provider or platform."},
}

func (g registryGuide) page() string {
	return "guides/" + g.slug + ".md"
}

func writeRegistryGuides(docs *os.Root, links registryLinks) error {
	for _, g := range registryGuides {
		body, err := g.render(links)
		if err != nil {
			return err
		}
		err = docs.WriteFile(filepath.FromSlash(g.page()), []byte(body), 0o600)
		if err != nil {
			return err
		}
	}
	return nil
}

func (g registryGuide) render(links registryLinks) (string, error) {
	sourceFS, file := links.location(g.source)
	raw, err := fs.ReadFile(sourceFS, file)
	if err != nil {
		return "", err
	}
	body := string(raw)
	if g == releaseNotesGuide {
		body, err = releaseNotesBody(body)
		if err != nil {
			return "", err
		}
	}
	body, err = links.rewrite(g.source, "docs/"+g.page(), body)
	if err != nil {
		return "", err
	}
	title, _, _ := strings.Cut(body, "\n")
	if !strings.HasPrefix(title, "# ") {
		return "", fmt.Errorf("%s needs a title", g.source)
	}
	header := fmt.Sprintf("---\npage_title: %q\nsubcategory: %q\ndescription: |-\n  %s\n---\n\n", strings.TrimPrefix(title, "# "), g.category, g.description)
	return header + body, nil
}
