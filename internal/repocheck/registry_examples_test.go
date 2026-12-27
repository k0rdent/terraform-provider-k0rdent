package repocheck

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var providerRequirement = regexp.MustCompile(`(?s)\bk0rdent\s*=\s*\{([^{}]*\bsource\s*=\s*"[^"\n]*k0rdent/k0rdent"[^{}]*)\}`)
var providerMinorPin = regexp.MustCompile(`\bversion\s*=\s*"~> 0\.2\.0"`)

func TestPublishedExamplesPinProviderMinor(t *testing.T) {
	root := repoRoot(t)
	for _, dir := range []string{"docs", "examples", "templates", "internal/testutil/testdata"} {
		err := fs.WalkDir(os.DirFS(root), dir, func(name string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return err
			}
			switch filepath.Ext(name) {
			case ".md", ".tf", ".tmpl":
			default:
				return nil
			}
			for _, requirement := range providerRequirement.FindAllString(requirePageText(t, root, name), -1) {
				if !providerMinorPin.MatchString(requirement) {
					t.Errorf("%s must pin the provider with version = \"~> 0.2.0\": %s", name, requirement)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestRegistryWalkthroughFilesMatchExamples(t *testing.T) {
	root := repoRoot(t)
	for source, guide := range map[string]string{
		"examples/walkthrough":          "walkthrough-hardware",
		"examples/gpu-cluster-pipeline": "gpu-cluster-pipeline",
		"examples/live":                 "walkthrough",
	} {
		t.Run(guide, func(t *testing.T) {
			page := requirePageText(t, root, "docs/guides/"+guide+".md")
			err := fs.WalkDir(os.DirFS(root), source, func(name string, entry fs.DirEntry, err error) error {
				if err != nil || entry.IsDir() {
					return err
				}
				language := map[string]string{".tf": "terraform", ".tfvars": "terraform", ".sh": "text"}[filepath.Ext(name)]
				if language != "" {
					checkRegistryExample(t, root, page, name, language)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func checkRegistryExample(t *testing.T, root, page, name, language string) {
	t.Helper()
	source := requirePageText(t, root, name)
	heading := "\n### `" + name + "`\n\n"
	want := heading + "```" + language + "\n" + source + "```\n"
	if strings.Count(page, heading) != 1 || !strings.Contains(page, want) {
		t.Errorf("guide must contain one unchanged fenced copy of %s", name)
	}
}

func TestRegistryGuideSourcesAreCanonical(t *testing.T) {
	root := repoRoot(t)
	for _, slug := range []string{
		"build-from-source", "distribution", "install", "known-limitations", "local-demo",
		"performance", "support-matrix", "walkthrough", "walkthrough-api", "walkthrough-hardware",
	} {
		requirePageText(t, root, "docs/guides/"+slug+".md", "page_title:")
		if _, err := os.Stat(filepath.Join(root, "docs", slug+".md")); !os.IsNotExist(err) {
			t.Errorf("docs/%s.md must have a single published guide: %v", slug, err)
		}
	}
}
