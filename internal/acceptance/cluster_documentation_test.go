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

// A create kept after a timeout or an unconfirmed read, then failed by the
// platform, takes an in-place wait before the replacing plan. Each page that
// describes replacement after a failed create says so.
func TestDocsDescribeTheKeptCreateLaterFailed(t *testing.T) {
	t.Parallel()
	for page, wants := range map[string][]string{
		filepath.Join("resources", "kubernetes_cluster.md"): {
			"A create kept after a timeout or an unconfirmed read that the platform then failed under its own operation is the exception",
			"which the platform fails later, takes one more run",
			"a read that answers another UID or none, which is never recorded as a failure",
		},
		filepath.Join("guides", "import.md"): {
			"unconfirmed read that the platform fails later takes one more run",
			"A readback that answers another UID or none warns the same way",
		},
	} {
		raw, err := os.ReadFile(filepath.Join("..", "..", "docs", page))
		if err != nil {
			t.Fatal(err)
		}
		text := strings.Join(strings.Fields(string(raw)), " ")
		for _, want := range wants {
			if !strings.Contains(text, want) {
				t.Errorf("%s doesn't say %q", page, want)
			}
		}
	}
}
