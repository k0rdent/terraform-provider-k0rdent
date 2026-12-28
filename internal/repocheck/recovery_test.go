package repocheck

import (
	"strings"
	"testing"
)

func TestRecoveryDocumentsOwnershipAndReadiness(t *testing.T) {
	root := repoRoot(t)
	requirePageText(t, root, "templates/guides/import.md.tmpl", "saves the row last", "completion time", "Continue only if it doesn't replace the cluster", "Missing execution ID")
	requirePageText(t, root, "templates/guides/apply-lifecycle.md.tmpl", "`terraform untaint` clears Terraform's taint only", "fresh token", "import")
	requirePageText(t, root, "internal/provider/provider.go", "ready", "ownership work", "active-state postcondition")
}

func TestStoppedCreateTracesRetainEvidence(t *testing.T) {
	for _, name := range []string{"keep-timeout", "taint-timeout", "interrupt-with-token", "timeout-with-token-alone", "network-create-and-resume", "post-acceptance-deleting", "resume-updating"} {
		want := "private create_unsettled = true"
		if name == "post-acceptance-deleting" {
			want = "Plan again after the cluster answers 404."
		}
		requirePageText(t, repoRoot(t), "internal/acceptance/testdata/lifecycle/"+name+".golden", want)
	}
}

func TestClusterRecoveryOverview(t *testing.T) {
	page := requirePageText(t, repoRoot(t), "docs/resources/kubernetes_cluster.md")
	_, body, ok := strings.Cut(page, "# k0rdent_kubernetes_cluster (Resource)")
	if !ok {
		t.Fatal("cluster resource is missing its body")
	}
	for _, rule := range []string{
		"A token cannot prove the original UID", "Only destroy requests cancellation automatically",
		"A destroy-first replacement", "A create-before-destroy replacement", "finds the cluster of an earlier run and can't finish it saves no row",
		"An interrupted wait for an accepted create with a verified UID keeps the row untainted by default",
		"A timeout taints a retained create row by default",
	} {
		if !strings.Contains(body, rule) {
			t.Errorf("missing %q from the cluster resource body", rule)
		}
	}
}

func TestRecoveryNeedsMoreThanAnEmptyPlan(t *testing.T) {
	root := repoRoot(t)
	requirePageText(t, root, "docs/index.md", "An empty plan does not prove readiness", "untaint", "tainted object that hasn't failed")
	requirePageText(t, root, "docs/resources/kubernetes_cluster.md", "Pending execution evidence alone does not schedule a wait", "finds the cluster of an earlier run and can't finish it saves no row")
	requirePageText(t, root, "docs/design/shared-lifecycle.md", "An empty plan does not prove readiness", "no new row")
}

func TestRecoverySentenceLength(t *testing.T) {
	for file, starts := range map[string][]string{
		"templates/guides/apply-lifecycle.md.tmpl": {"`terraform untaint` clears Terraform's taint only"},
		"docs/guides/apply-lifecycle.md":           {"`terraform untaint` clears Terraform's taint only"},
		"docs/design/shared-lifecycle.md":          {"With `on_create_timeout = \"keep\"`", "For an accepted cluster with a verified UID"},
	} {
		for _, start := range starts {
			page := requirePageText(t, repoRoot(t), file, start)
			_, tail, _ := strings.Cut(page, start)
			sentence, _, _ := strings.Cut(start+tail, ".")
			if count := len(strings.Fields(sentence)); count > 25 {
				t.Errorf("%s: %d words in %s", file, count, sentence)
			}
		}
	}
}
