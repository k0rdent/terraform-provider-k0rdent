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
	clause := "The only replacement that doesn't need `allow_replace` is a failed create retained with [`on_create_timeout = \"keep\"`](#on_create_timeout)"
	if got := strings.Count(text, clause); got != 2 {
		t.Fatalf("failed-create replacement documentation occurs %d times, want overview and state description", got)
	}
	state := strings.SplitN(text, "- `state` (String)", 2)
	if len(state) != 2 || !strings.Contains(strings.SplitN(state[1], "\n", 2)[0], clause) {
		t.Fatal("the state description doesn't name and link the failed-create replacement exception")
	}
	for _, want := range []string{"operation completion time", "missing execution ID or completion time"} {
		if !strings.Contains(text, want) {
			t.Errorf("the operation guard documentation doesn't say %q", want)
		}
	}
}
