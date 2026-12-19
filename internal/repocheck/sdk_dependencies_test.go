package repocheck

import (
	"os/exec"
	"slices"
	"strings"
	"testing"
)

const sdkModulePath = "github.com/k0rdent/terraform-provider-k0rdent"

func TestSDKDependencyClosure(t *testing.T) {
	for _, path := range forbiddenSDKDependencies(t, repoRoot(t)) {
		t.Errorf("internal/k0rdent/... depends on %s", path)
	}
}

func forbiddenSDKDependencies(t *testing.T, root string) []string {
	t.Helper()
	// Without -test, go list follows production imports only.
	cmd := exec.CommandContext(t.Context(), "go", "list", "-deps", "./internal/k0rdent/...")
	cmd.Dir = root
	cmd.Env = append(cmd.Environ(), "GOWORK=off")
	out, err := cmd.Output()
	if err != nil {
		if exit, ok := err.(*exec.ExitError); ok {
			t.Fatalf("go list -deps: %v\n%s", err, exit.Stderr)
		}
		t.Fatal(err)
	}
	const provider = sdkModulePath + "/internal/provider"
	var forbidden []string
	foundSDK := false
	for _, path := range strings.Fields(string(out)) {
		if path == sdkModulePath+"/internal/k0rdent" || strings.HasPrefix(path, sdkModulePath+"/internal/k0rdent/") {
			foundSDK = true
		}
		if path == provider || strings.HasPrefix(path, provider+"/") || strings.HasPrefix(path, "github.com/hashicorp/terraform") {
			forbidden = append(forbidden, path)
		}
	}
	if !foundSDK {
		t.Fatal("go list found no SDK packages")
	}
	slices.Sort(forbidden)
	return forbidden
}

func TestSDKDependencyClosureDetectsProviderSubpackage(t *testing.T) {
	const child = sdkModulePath + "/internal/provider/child"
	root := writeTree(t, map[string]string{
		"go.mod":                           "module " + sdkModulePath + "\ngo 1.22\n",
		"internal/provider/child/child.go": "package child\n",
		"internal/k0rdent/client.go":       "package k0rdent\nimport _ \"" + child + "\"\n",
	})
	if got := forbiddenSDKDependencies(t, root); !slices.Equal(got, []string{child}) {
		t.Fatalf("forbidden dependencies = %v, want [%s]", got, child)
	}
}

func TestSDKDependencyClosureDetectsIndirectImports(t *testing.T) {
	const framework = "github.com/hashicorp/terraform-plugin-framework"
	root := writeTree(t, map[string]string{
		"go.mod":                                 "module " + sdkModulePath + "\n\ngo 1.22\nrequire " + framework + " v1.0.0\nreplace " + framework + " => ./framework\n",
		"framework/go.mod":                       "module " + framework + "\ngo 1.22\n",
		"framework/types/types.go":               "package types\n",
		"internal/provider/provider.go":          "package provider\n",
		"internal/provider/testonly/test.go":     "package testonly\n",
		"internal/k0rdent/client/client.go":      "package client\nimport _ \"" + sdkModulePath + "/internal/helper\"\n",
		"internal/k0rdent/client/client_test.go": "package client\nimport _ \"" + sdkModulePath + "/internal/provider/testonly\"\n",
		"internal/helper/helper.go":              "package helper\nimport _ \"" + sdkModulePath + "/internal/provider\"\nimport _ \"" + framework + "/types\"\n",
	})
	want := []string{framework + "/types", sdkModulePath + "/internal/provider"}
	if got := forbiddenSDKDependencies(t, root); !slices.Equal(got, want) {
		t.Fatalf("forbidden dependencies = %v, want %v", got, want)
	}
}
