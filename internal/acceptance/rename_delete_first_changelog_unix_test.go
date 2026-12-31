//go:build unix

package acceptance

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAccRename_DeleteFirstFailureIsDescribed(t *testing.T) {
	fakeOnly(t, "it orders requests and checks that a failed rename lost the object")
	t.Parallel()
	kind := adoptingKinds()[0]
	const id = "acc-rename-delete-first-fails"
	c := newCLIRun(t)
	path := kind.collection + "/" + id
	proxyCluster(t, c, func(resp *http.Response) error {
		if resp.Request.Method == http.MethodDelete && resp.Request.URL.Path == path && resp.StatusCode == http.StatusNoContent {
			return os.WriteFile(filepath.Join(c.dir, deleteStarted), nil, 0o600)
		}
		return nil
	})
	c.destroyOnCleanup()
	writeAliased(c, kind.block("a", id, ""))
	c.must("apply", "-auto-approve")
	afterDelete := strings.Replace(newAddressWaits(), "  provisioner", "  input = false\n  provisioner", 1)
	writeAliased(c, kind.block("b", id, afterTheDelete+`
  lifecycle {
    precondition {
      condition     = terraform_data.deleted.output == true
      error_message = "The new address is refused by this test."
    }
  }
`), afterDelete)
	out, code := c.runCode("apply", "-auto-approve")
	if code != 1 || !strings.Contains(out, "The new address is refused by this test.") {
		t.Fatalf("apply exited %d without refusing the new address:\n%s", code, out)
	}
	requireGoneFromFake(t, path)
	for _, address := range []string{"a", "b"} {
		if rows := c.rowsAt(kind.resource + "." + address); len(rows) != 0 {
			t.Errorf("the rename left rows at %s: %v", address, rows)
		}
	}

	notes, err := os.ReadFile("../../CHANGELOG.md")
	if err != nil {
		t.Fatal(err)
	}
	line := ""
	for candidate := range strings.SplitSeq(string(notes), "\n") {
		if strings.Contains(candidate, "exchange the IDs of existing resources") {
			line = candidate
			break
		}
	}
	if !strings.Contains(line, "can delete the object before the create at the new address runs") {
		t.Errorf("the changelog does not describe the delete-first failure:\n%s", line)
	}
}
