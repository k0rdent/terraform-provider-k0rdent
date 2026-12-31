package realapi

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func TestScopeProjectTerraformInheritsTheChildLock(t *testing.T) {
	t.Chdir("../..")
	proofDir := t.TempDir()
	cli := filepath.Join(proofDir, "terraform")
	script := `#!/bin/sh
set -eu
test "$1" = apply
test /proc/$$/fd/3 -ef ../children.lock
printf 'inherited\n' > ../result
`
	if err := os.WriteFile(cli, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	api, err := k0rdent.New(sweepTestEndpoint, k0rdent.WithTransport(scopeProjectTransport{
		http.HandlerFunc(http.NotFound),
	}))
	if err != nil {
		t.Fatal(err)
	}
	project := ScopeProject{api: api, org: "test-org", region: "east", environment: map[string]string{}}
	if runErr := project.Run(t.Context(), proofDir, cli, io.Discard, func(string) error { return nil }); runErr != nil {
		t.Fatal(runErr)
	}
	got, err := os.ReadFile(filepath.Join(proofDir, "result"))
	if err != nil || string(got) != "inherited\n" {
		t.Fatalf("Terraform recorded %q: %v", got, err)
	}
}
