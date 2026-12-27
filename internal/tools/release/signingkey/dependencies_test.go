package main

import (
	"os/exec"
	"strings"
	"testing"
)

func TestSigningKeyDependencyClosure(t *testing.T) {
	const format = `{{if and (not .Standard) .Module}}{{if ne .Module.Path "github.com/k0rdent/terraform-provider-k0rdent"}}{{.Module.Path}}{{end}}{{end}}`
	cmd := exec.Command("go", "list", "-deps", "-f", format, ".")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go list -deps: %v\n%s", err, out)
	}
	if modules := strings.TrimSpace(string(out)); modules != "" {
		t.Fatalf("signing-key gained third-party module dependencies:\n%s", modules)
	}
}
