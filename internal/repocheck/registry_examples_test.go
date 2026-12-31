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
	const hardware = "walkthrough-hardware"
	walkthroughGuides := map[string]string{
		"cluster/main.tf":                      hardware,
		"cluster/terraform.tfvars":             hardware,
		"cluster-own-project/main.tf":          hardware,
		"cluster-own-project/terraform.tfvars": hardware,
		"look/main.tf":                         hardware,
		"nodes/main.tf":                        hardware,
		"nodes/terraform.tfvars":               hardware,
		"network/main.tf":                      hardware + "-network",
		"network/terraform.tfvars":             hardware + "-network",
		"full/main.tf":                         hardware + "-full-reference",
		"full/outputs.tf":                      hardware + "-full-reference",
		"full/terraform.tfvars":                hardware + "-full",
		"full/variables.tf":                    hardware + "-full",
		"setup.sh":                             hardware + "-local-build",
		"walkthrough.sh":                       hardware + "-local-build",
	}
	for source, guide := range map[string]string{
		"examples/walkthrough":          "",
		"examples/gpu-cluster-pipeline": "gpu-cluster-pipeline",
		"examples/live":                 "walkthrough",
	} {
		t.Run(source, func(t *testing.T) {
			checkRegistryWalkthroughSource(t, root, source, guide, walkthroughGuides)
		})
	}
}

func checkRegistryWalkthroughSource(t *testing.T, root, source, guide string, walkthroughGuides map[string]string) {
	t.Helper()
	pages := make(map[string]string)
	err := fs.WalkDir(os.DirFS(root), source, func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		language := map[string]string{".tf": "terraform", ".tfvars": "terraform", ".sh": "text"}[filepath.Ext(name)]
		if language == "" {
			return nil
		}
		wantGuide := guide
		if source == "examples/walkthrough" {
			wantGuide = walkthroughGuides[strings.TrimPrefix(name, source+"/")]
		}
		if wantGuide == "" {
			t.Errorf("%s has no assigned guide", name)
			return nil
		}
		pagePath := "docs/guides/" + wantGuide + ".md"
		if _, ok := pages[pagePath]; !ok {
			pages[pagePath] = requirePageText(t, root, pagePath)
		}
		checkRegistryExample(t, root, pagePath, pages[pagePath], name, language)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func checkRegistryExample(t *testing.T, root, pagePath, page, name, language string) {
	t.Helper()
	source := requirePageText(t, root, name)
	heading := "\n### `" + name + "`\n\n"
	want := heading + "```" + language + "\n" + source + "```\n"
	if strings.Count(page, heading) != 1 || !strings.Contains(page, want) {
		t.Errorf("%s must contain one unchanged fenced copy of %s", pagePath, name)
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

func TestGPUPipelineGuideDistinguishesPoolPlanFromApply(t *testing.T) {
	page := requirePageText(t, repoRoot(t), "docs/guides/gpu-cluster-pipeline.md")
	for _, timing := range []string{
		"Label or taint keys with invalid syntax fail validation, including during destroy planning.",
		"Reserved keys fail the plan for a new cluster.",
		"For an in-place edit, a forced replacement (`-replace`), or a tainted cluster, the plan warns about reserved keys and apply rejects them.",
		"For a forced replacement or a tainted cluster, apply stops before deleting the existing cluster.",
	} {
		if !strings.Contains(strings.Join(strings.Fields(page), " "), timing) {
			t.Errorf("the GPU pipeline guide must say %q", timing)
		}
	}
}

func TestRecoveryGuidesDescribeSecurityGroupDetachAndImport(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	requirePageText(t, root, "docs/guides/known-limitations.md",
		"Keep the security group in the configuration", "remove its attachments and apply",
		"remove the security group and apply again")
	requirePageText(t, root, "docs/guides/import.md",
		"An import loses the provider's record of a failed create",
		"update the imported object in place or replace it",
		"terraform plan -out=import-review.tfplan", "terraform show import-review.tfplan")
}
