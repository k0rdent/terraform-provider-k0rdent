package repocheck

import "testing"

func TestRegistryReadersCanFindCompatibilityGuide(t *testing.T) {
	root := repoRoot(t)
	requirePageText(t, root, "docs/index.md", "](guides/compatibility.md)")
	for _, kind := range []string{"data-sources", "ephemeral-resources"} {
		requirePageText(t, root, "docs/"+kind+"/cluster_kubeconfig.md", "](../guides/compatibility.md#kubeconfig-metadata)")
	}
	requirePageText(t, root, "docs/guides/compatibility.md", "### Kubeconfig metadata", "## Deprecation policy", "## Migrations", "issued_for", "available")
}

func TestRegistryReadersCanFindProviderGuides(t *testing.T) {
	root := repoRoot(t)
	for _, guide := range []string{
		"install", "authentication", "getting-started", "support-matrix", "walkthrough",
		"gpu-cluster-pipeline", "known-limitations", "performance", "cluster-type-upgrades", "hardcoded-values",
	} {
		requirePageText(t, root, "docs/index.md", "](guides/"+guide+".md)")
	}
	requirePageText(t, root, "docs/resources/kubernetes_cluster.md",
		"](../guides/cluster-type-upgrades.md)",
		"](../list-resources/kubernetes_cluster.md)")
	requirePageText(t, root, "docs/guides/cluster-type-upgrades.md",
		"API v1.3.3 contract", "upgrades for clusters with a hosted\ncontrol plane", "`upgradeCluster`",
		"](../resources/kubernetes_cluster.md#required)")
	requirePageText(t, root, "docs/guides/gpu-cluster-pipeline.md",
		"](#example-files)",
		"](import.md#recover-a-cluster-after-a-lost-runner)",
		"](../data-sources/cluster_type_version.md)",
		"](../ephemeral-resources/cluster_kubeconfig.md)")
	requirePageText(t, root, "docs/guides/install.md",
		"](distribution.md)", "](getting-started.md)",
		"](release-verification.md#public-key)")
}
