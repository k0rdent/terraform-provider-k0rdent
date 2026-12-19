package repocheck

import (
	"strings"
	"testing"
)

func TestRecoveryDocumentsOwnershipAndReadiness(t *testing.T) {
	root := repoRoot(t)
	requirePageText(t, root, "templates/guides/import.md.tmpl", "pending receipt", "completion time", "before applying", "Missing execution ID")
	requirePageText(t, root, "templates/guides/apply-lifecycle.md.tmpl", "held in state", "fresh token", "import")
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
	root := repoRoot(t)
	page := requirePageText(t, root, "docs/resources/kubernetes_cluster.md", "A token cannot prove the original UID", "Only destroy requests cancellation automatically", "A destroy-first replacement", "A create-before-destroy replacement")
	header, body, ok := strings.Cut(page, "# k0rdent_kubernetes_cluster (Resource)")
	for _, section := range []string{header, body} {
		for _, rule := range []string{"A token cannot prove the original UID", "Only destroy requests cancellation automatically", "An unsettled claim leaves no new row",
			"An interrupted wait for an accepted create with a verified UID keeps the row untainted by default", "A timeout taints a retained create row by default"} {
			if !ok || !strings.Contains(section, rule) {
				t.Errorf("missing %q from cluster summary or body", rule)
			}
		}
	}
}

func TestRecoveryNeedsMoreThanAnEmptyPlan(t *testing.T) {
	root := repoRoot(t)
	requirePageText(t, root, "docs/index.md", "An empty plan does not prove readiness", "untaint", "tainted row")
	requirePageText(t, root, "docs/resources/kubernetes_cluster.md", "Pending execution evidence alone does not schedule a wait", "A refused claim leaves no new row")
	requirePageText(t, root, "docs/design/shared-lifecycle.md", "An empty plan does not prove readiness", "no new row")
}

func TestRecoverySentenceLength(t *testing.T) {
	for file, starts := range map[string][]string{
		"templates/guides/apply-lifecycle.md.tmpl": {"For an accepted create held in state"},
		"docs/guides/apply-lifecycle.md":           {"For an accepted create held in state"},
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
