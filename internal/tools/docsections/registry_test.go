package main

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEveryDocumentationPageHasAnAudience(t *testing.T) {
	dir := filepath.Join("..", "..", "..", "docs")
	pages, err := filepath.Glob(filepath.Join(dir, "*.md"))
	if err != nil || len(pages) == 0 {
		t.Fatalf("listing documentation: %v", err)
	}
	// These explain repository checks or maintainer procedures. The installation
	// guide covers signature verification for people installing the provider.
	classified := map[string]bool{
		"changelog-validation.md": true, "fake-api-drift.md": true,
		"provider-client-generation.md": true, "public-text-check.md": true,
		"release-signing.md": true, "test-prerequisites.md": true, "testing-matrix.md": true,
	}
	for _, g := range registryGuides {
		name := strings.TrimPrefix(g.source, "docs/")
		if classified[name] {
			t.Errorf("%s has two audiences", g.source)
		}
		classified[name] = true
	}
	for _, p := range pages {
		if name := filepath.Base(p); name != "index.md" && !classified[name] {
			t.Errorf("publish %s as a registry guide or explain its maintainer audience", name)
		}
	}
}

func TestRegistryGuideContents(t *testing.T) {
	dir := filepath.Join("..", "..", "..", "docs")
	links := newRegistryLinks(dir)
	for _, g := range registryGuides {
		if g == releaseNotesGuide {
			continue // The changelog has a preamble and a release procedure outside its version sections.
		}
		sourceFS, file := links.location(g.source)
		raw, err := fs.ReadFile(sourceFS, file)
		if err != nil {
			t.Fatal(err)
		}
		published, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(g.page())))
		if err != nil {
			t.Fatal(err)
		}
		want, err := links.rewrite(g.source, "docs/"+g.page(), string(raw))
		if err != nil {
			t.Fatal(err)
		}
		_, body, ok := strings.Cut(string(published), "\n---\n\n")
		if !ok || body != want {
			t.Errorf("run make docs to refresh %s", g.slug)
		}
	}
}

func TestRegistryLinkDestinations(t *testing.T) {
	root := t.TempDir()
	for _, file := range []string{
		"docs/index.md", "docs/guides/cluster-type-upgrades.md", "docs/guides/hardcoded-values.md",
		"docs/guides/gpu-cluster-pipeline.md",
		"docs/guides/install.md", "docs/public-compatibility.md", "docs/resources/kubernetes_cluster.md",
		"docs/list-resources/kubernetes_cluster.md", "docs/data-sources/cluster_type_version.md",
		"docs/ephemeral-resources/cluster_kubeconfig.md", "docs/actions/cluster_cancel_operation.md",
		"examples/gpu-cluster-pipeline/README.md", "examples/gpu-cluster-pipeline/main.tf",
		"internal/k0rdent/spec/openapi.yaml", "SECURITY.md",
	} {
		name := filepath.Join(root, filepath.FromSlash(file))
		if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	links := newRegistryLinks(filepath.Join(root, "docs"))
	const overview = "docs/index.md"
	const clusterGuide = "docs/guides/cluster-type-upgrades.md"
	const gpuSource = "examples/gpu-cluster-pipeline/README.md"
	const gpuPage = "docs/guides/gpu-cluster-pipeline.md"
	const installPage = "docs/guides/install.md"
	const github = "https://github.com/k0rdent/terraform-provider-k0rdent/"
	for _, tc := range []struct{ source, page, dest, want string }{
		{overview, overview, "guides/hardcoded-values.md", "guides/hardcoded-values.md"},
		{overview, overview, "guides/cluster-type-upgrades.md", "guides/cluster-type-upgrades.md"},
		{overview, overview, "guides/gpu-cluster-pipeline.md", "guides/gpu-cluster-pipeline.md"},
		{overview, overview, "../examples/gpu-cluster-pipeline/README.md", github + "blob/main/examples/gpu-cluster-pipeline/README.md"},
		{installPage, installPage, "hardcoded-values.md", "hardcoded-values.md"},
		{installPage, installPage, "../public-compatibility.md", "compatibility.md"},
		{installPage, installPage, "../index.md", "../index.md"},
		{installPage, installPage, "../../SECURITY.md#release-signatures", github + "blob/main/SECURITY.md#release-signatures"},
		{clusterGuide, clusterGuide, "../resources/kubernetes_cluster.md#required", "../resources/kubernetes_cluster.md#required"},
		{clusterGuide, clusterGuide, "../../internal/k0rdent/spec/openapi.yaml#L1089-L1124", github + "blob/main/internal/k0rdent/spec/openapi.yaml#L1089-L1124"},
		{"docs/resources/kubernetes_cluster.md", "docs/resources/kubernetes_cluster.md", "../list-resources/kubernetes_cluster.md", "../list-resources/kubernetes_cluster.md"},
		{gpuSource, gpuPage, "../../docs/public-compatibility.md#kubeconfig-metadata", "compatibility.md#kubeconfig-metadata"},
		{gpuSource, gpuPage, "../../docs/data-sources/cluster_type_version.md?mode=ref#required", "../data-sources/cluster_type_version.md?mode=ref#required"},
		{gpuSource, gpuPage, "../../docs/ephemeral-resources/cluster_kubeconfig.md", "../ephemeral-resources/cluster_kubeconfig.md"},
		{gpuSource, gpuPage, "../../docs/actions/cluster_cancel_operation.md", "../actions/cluster_cancel_operation.md"},
		{gpuSource, gpuPage, "../../SECURITY.md#release-signatures", github + "blob/main/SECURITY.md#release-signatures"},
		{gpuSource, gpuPage, "../SECURITY.md#release-signatures", ""},
		{gpuSource, gpuPage, "main.tf", github + "blob/main/examples/gpu-cluster-pipeline/main.tf"},
		{gpuSource, gpuPage, ".", github + "tree/main/examples/gpu-cluster-pipeline"},
		{overview, overview, "../examples/gpu-cluster-pipeline/", github + "tree/main/examples/gpu-cluster-pipeline"},
		{overview, overview, "../../other-repo/README.md", ""},
		{overview, overview, "resources/missing.md", ""},
	} {
		t.Run(tc.source+"/"+tc.dest, func(t *testing.T) {
			href, err := links.destination(tc.source, tc.page, tc.dest)
			switch {
			case tc.want == "" && err == nil:
				t.Errorf("accepted broken target %s", tc.dest)
			case tc.want != "" && (err != nil || href != tc.want):
				t.Errorf("got %q (%v), want %q", href, err, tc.want)
			}
		})
	}
}

func TestRegistryLinksPreserveCodeAndAnchors(t *testing.T) {
	links := newRegistryLinks(t.TempDir())
	const body = "[Heading](#schema) and [external](https://example.com/a.md).\n" +
		"Pattern `[a-z]([-a-z0-9]*[a-z0-9])` and `[demo](path.md)`.\n" +
		"````md\n```\n[link](example.md)\n````\n" +
		"~~~md\n[link](example.md)\n~~~\n"
	got, err := links.rewrite("docs/index.md", "docs/index.md", body)
	if err != nil || got != body {
		t.Fatalf("got %q (%v), want %q", got, err, body)
	}
}

func TestRegistryLinksRewriteWrappedLabels(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "docs")
	if err := os.MkdirAll(filepath.Join(dir, "guides"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "guides", "known-limitations.md"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	links := newRegistryLinks(dir)
	const label = "[replacing a derived ID with refresh\nskipped]"
	const page = "docs/guides/apply-lifecycle.md"
	got, err := links.rewrite(page, page, label+"(../guides/known-limitations.md#replacing-a-derived-id-with-refresh-skipped)")
	want := label + "(known-limitations.md#replacing-a-derived-id-with-refresh-skipped)"
	if err != nil || got != want {
		t.Fatalf("got %q (%v), want %q", got, err, want)
	}
}

func TestReleaseNotesKeepEveryVersionSection(t *testing.T) {
	const changelog = "# Changelog\n\nMaintainer instructions.\n\n" +
		"## 1.1.0 (Unreleased)\n\nFEATURES:\n\n* **New Action:** `k0rdent_example`\n\n" +
		"## 1.0.0 (December 7, 2026)\n\nNOTES:\n\n* provider: Earlier change.\n\n" +
		"## [0.1.0] - 2026-11-06, recorded before .changelog/\n\n### Added\n\n- Original release.\n\n" +
		"## Release procedure\n\nInstructions for tagging.\n"
	const want = "# Release notes\n\n" +
		"## 1.1.0 (Unreleased)\n\nFEATURES:\n\n* New Action: `k0rdent_example`\n\n" +
		"## 1.0.0 (December 7, 2026)\n\nNOTES:\n\n* provider: Earlier change.\n\n" +
		"## [0.1.0] - 2026-11-06, recorded before .changelog/\n\n### Added\n\n- Original release.\n"
	got, err := releaseNotesBody(changelog)
	if err != nil || got != want {
		t.Fatalf("release notes = %q (%v), want %q", got, err, want)
	}
}
