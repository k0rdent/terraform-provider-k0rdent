package acceptance

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestClusterDocumentsFailedCreateReplacement(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile(filepath.Join("..", "..", "docs", "resources", "kubernetes_cluster.md"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	clause := "A failed create retained with [`on_create_timeout = \"keep\"`](#on_create_timeout) is an exception to the provider's replacement guard"
	if got := strings.Count(text, clause); got != 2 {
		t.Fatalf("failed-create replacement documentation occurs %d times, want overview and state description", got)
	}
	state := strings.SplitN(text, "- `state` (String)", 2)
	if len(state) != 2 || !strings.Contains(strings.SplitN(state[1], "\n", 2)[0], clause) {
		t.Fatal("the state description doesn't name and link the failed-create replacement exception")
	}
	for _, want := range []string{"operation completion time", "missing execution ID or completion time", "Terraform's own `-replace` and taint-driven replacement are outside that guard"} {
		if !strings.Contains(text, want) {
			t.Errorf("the operation guard documentation doesn't say %q", want)
		}
	}
}
