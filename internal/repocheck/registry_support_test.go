package repocheck

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRegistrySupportAndVerification(t *testing.T) {
	root := repoRoot(t)
	requirePageText(t, root, "docs/guides/support.md", "](support-matrix.md)",
		"https://github.com/k0rdent/terraform-provider-k0rdent/issues/new/choose",
		"Request ID", "Operation ID", "TF_LOG_PROVIDER=TRACE", "TF_LOG_PROVIDER=INFO",
		"`operation_id`", "`attempt`", "`request_id`", "X-Request-ID",
		"Remove credentials, tokens, kubeconfigs and webhook secrets")
	if strings.Contains(requirePageText(t, root, "README.md"), "TF_LOG_PROVIDER=TRACE") {
		t.Error("link to the Registry support guide for provider logging instructions")
	}
	requirePageText(t, root, "docs/guides/security.md",
		"https://github.com/k0rdent/terraform-provider-k0rdent/security/advisories/new",
		"](release-verification.md)", "latest release")
	key := requirePageText(t, root, "docs/signing-key.asc")
	requirePageText(t, root, "docs/guides/release-verification.md", "```text\n"+key+"```",
		"B21783BFD3FD4F365F33DE67F36CA5FCE570B234", "gpg --batch", "sha256sum --check")
}

// The provider keeps no files on a runner. Early builds of 0.2.0 did, in a
// private directory that the guides told every pipeline to provide. No page may
// ask for it again, or name the errors it gave.
func TestRegistryAsksForNoReservationDirectory(t *testing.T) {
	root := repoRoot(t)
	var pages int
	for _, dir := range []string{"docs/guides", "docs/resources", "templates", "examples"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() || !strings.Contains(entry.Name(), ".md") {
				return err
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			pages++
			text := strings.Join(strings.Fields(string(raw)), " ")
			for _, gone := range []string{
				"`TF_DATA_DIR`", "TF_DATA_DIR=", "`k0rdent-provider`", "chmod go-w", "reservation file", "reservation directory",
				"Could not reserve the derived create ID", "Could not check the derived create before deleting", "create_receipt_digest",
			} {
				if strings.Contains(text, gone) {
					t.Errorf("%s still says %q", path, gone)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if pages == 0 {
		t.Fatal("no page was read")
	}
}
