package repocheck

import (
	"path"
	"slices"
	"strings"
	"testing"

	fwprovider "github.com/hashicorp/terraform-plugin-framework/provider"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

// platformVersionUses is where files name a setting for the platform's API
// version. The records in ci/ and the Go code that writes them have an
// `api_version` field of their own, so there only the variable counts.
func platformVersionUses(files map[string]string) []string {
	argument, suffix := "api"+"_version", "API"+"_VERSION"
	var uses []string
	for name, text := range files {
		found := strings.Contains(text, provider.EnvVar(suffix)) || strings.Contains(text, `"`+suffix+`"`)
		if slices.Contains([]string{".tf", ".tfvars", ".md", ".tmpl", ".hcl"}, path.Ext(name)) {
			found = found || strings.Contains(text, argument)
		}
		if found {
			uses = append(uses, name)
		}
	}
	slices.Sort(uses)
	return uses
}

// TestNobodySetsThePlatformVersion checks that the provider exposes no API
// version setting. Scaling a pool from zero previously depended on that setting.
func TestNobodySetsThePlatformVersion(t *testing.T) {
	t.Parallel()
	var schema fwprovider.SchemaResponse
	provider.New("test")().Schema(t.Context(), fwprovider.SchemaRequest{}, &schema)
	if len(schema.Schema.Attributes) == 0 {
		t.Fatal("the provider schema has no attributes to check")
	}
	for name := range schema.Schema.Attributes {
		if strings.Contains(name, "version") {
			t.Errorf("the provider block has %q. The provider has to work without being told a version", name)
		}
	}
	for _, name := range platformVersionUses(trackedFileTexts(t, repoRoot(t))) {
		t.Errorf("%s names a setting for the platform's API version. There is none", name)
	}
}

func TestPlatformVersionUsesFindsEachForm(t *testing.T) {
	t.Parallel()
	got := platformVersionUses(map[string]string{
		"examples/main.tf":     "provider \"k0rdent\" {\n  api" + "_version = \"v1.3.3\"\n}",
		"docs/guide.md":        "export " + provider.EnvVar("API"+"_VERSION") + "=v1.3.3",
		"internal/config.go":   `getenv(EnvVar("API` + `_VERSION"))`,
		"internal/record.go":   "`json:\"api" + "_version\"`",
		"ci/record.json":       `{"api` + `_version": "v1.3.3"}`,
		"internal/hardware.go": `os.Getenv("REAL_API` + `_VERSION")`,
	})
	if want := []string{"docs/guide.md", "examples/main.tf", "internal/config.go"}; !slices.Equal(got, want) {
		t.Errorf("found %v, want %v", got, want)
	}
}
