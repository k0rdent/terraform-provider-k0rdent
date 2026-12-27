package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestProviderCensusCountsReleaseTargets(t *testing.T) {
	t.Parallel()
	repo := t.TempDir()
	copyGraphDependencies(t, repo)
	manifest, err := os.ReadFile(filepath.Join("../../..", releaseManifest))
	if err != nil {
		t.Fatal(err)
	}
	writeGraphFixture(t, repo, releaseManifest, string(manifest))
	files := releaseGraphFixture()
	for name, source := range files {
		writeGraphFixture(t, repo, name, source)
	}
	reached, err := providerReachability(t.Context(), repo)
	if err != nil {
		t.Fatal(err)
	}
	want := []struct {
		path, method string
		owners       shares
	}{
		{"objects.go", "func sharedOperation", shares{0.5, 0.5}},
		{"target_windows.go", "func windowsOperation", shares{1}},
		{"nocgo.go", "func releaseOperation", shares{1}},
	}
	for _, check := range want {
		name := "internal/provider/" + check.path
		checkGraphBody(t, files[name], reached[name], check.method, check.owners)
		if n := countGraphBodies(files[name], reached[name], check.method); n != 1 {
			t.Errorf("%s has %d graph bodies, want one for all release targets", check.method, n)
		}
	}
	for _, name := range []string{"cgo.go", "ignored_windows_arm64.go"} {
		if witnesses := reached["internal/provider/"+name]; len(witnesses) != 0 {
			t.Errorf("%s has %d graph bodies in excluded context, want none", name, len(witnesses))
		}
	}
}

func TestProviderReleaseTargetsMatchesGoReleaser(t *testing.T) {
	t.Parallel()
	want := []releasePlatform{{"darwin", "amd64"}, {"darwin", "arm64"}, {"linux", "amd64"}, {"linux", "arm64"}, {"windows", "amd64"}}
	targets, err := providerReleaseTargets("../../..")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.EqualFunc(targets, want, func(target releaseTarget, platform releasePlatform) bool {
		return target.releasePlatform == platform && slices.Contains(target.flags, "-trimpath")
	}) {
		t.Errorf("targets = %v, want %v", targets, want)
	}
}

func TestProviderCensusCountsReleaseBuildTags(t *testing.T) {
	t.Parallel()
	const on = "internal/provider/release.go"
	const off = "internal/provider/default.go"
	const manifest = `builds:
  - id: tagged
    goos: [linux]
    goarch: [amd64]
    env: [CGO_ENABLED=0]
`
	const tagged = `//go:build release

package provider

func releaseOperation() { println("release") }
`
	const untagged = `//go:build !release

package provider

func releaseOperation() { println("default") }
`
	for name, constraint := range map[string]string{
		"flags":         "    flags: [-tags=release]\n",
		"tags":          "    tags: [release]\n",
		"tags override": "    flags: [-tags=default]\n    tags: [release]\n",
	} {
		t.Run(name, func(t *testing.T) {
			repo := t.TempDir()
			copyGraphDependencies(t, repo)
			writeGraphFixture(t, repo, releaseManifest, manifest+constraint)
			const objects = "internal/provider/objects.go"
			writeGraphFixture(t, repo, objects, releaseGraphFixture()[objects])
			writeGraphFixture(t, repo, on, tagged)
			writeGraphFixture(t, repo, off, untagged)
			reached, err := providerReachability(t.Context(), repo)
			if err != nil {
				t.Fatal(err)
			}
			checkGraphBody(t, tagged, reached[on], "func releaseOperation", shares{1})
			if len(reached[off]) > 0 {
				t.Errorf("untagged stub is not in the release: %v", reached[off])
			}
		})
	}
}

func countGraphBodies(source string, bodies []reachableBody, prefix string) int {
	var count int
	for _, body := range bodies {
		if strings.HasPrefix(source[body.start:body.end], prefix) {
			count++
		}
	}
	return count
}

func releaseGraphFixture() map[string]string {
	return map[string]string{
		"internal/provider/objects.go": `package provider
import (
 "context"
 "github.com/hashicorp/terraform-plugin-framework/resource"
)
type example struct{}
func (example) Create(context.Context, resource.CreateRequest, *resource.CreateResponse) { sharedOperation(); releaseOperation() }
func (example) Read(context.Context, resource.ReadRequest, *resource.ReadResponse) {}
func (example) Update(context.Context, resource.UpdateRequest, *resource.UpdateResponse) {}
func (example) Delete(context.Context, resource.DeleteRequest, *resource.DeleteResponse) {}
func (example) Schema(context.Context, resource.SchemaRequest, *resource.SchemaResponse) {}
func (example) Metadata(context.Context, resource.MetadataRequest, *resource.MetadataResponse) {}
func sharedOperation() { println("shared") }
`,
		"internal/provider/target_windows.go": `package provider
import (
 "context"
 "github.com/hashicorp/terraform-plugin-framework/datasource"
 "github.com/hashicorp/terraform-plugin-framework/resource"
)
func (example) ImportState(context.Context, resource.ImportStateRequest, *resource.ImportStateResponse) { windowsOperation() }
func windowsOperation() { println("windows") }
type windowsData struct{}
func (windowsData) Read(context.Context, datasource.ReadRequest, *datasource.ReadResponse) { sharedOperation() }
func (windowsData) Schema(context.Context, datasource.SchemaRequest, *datasource.SchemaResponse) {}
func (windowsData) Metadata(context.Context, datasource.MetadataRequest, *datasource.MetadataResponse) {}
`,
		"internal/provider/nocgo.go": `//go:build !cgo

package provider
func releaseOperation() { println("release cgo disabled") }
`,
		"internal/provider/cgo.go": `//go:build cgo

package provider
func releaseOperation() { println("host cgo enabled") }
`,
		"internal/provider/ignored_windows_arm64.go": `package provider
import (
 "context"
 "github.com/hashicorp/terraform-plugin-framework/resource"
)
func (example) ImportState(context.Context, resource.ImportStateRequest, *resource.ImportStateResponse) { println("unreleased") }
`,
	}
}
