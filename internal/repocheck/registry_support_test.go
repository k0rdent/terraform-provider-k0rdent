package repocheck

import (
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

func TestRegistryReservationDirectory(t *testing.T) {
	root := repoRoot(t)
	for _, file := range []string{"remote-state.md", "credential-reference.md"} {
		requirePageText(t, root, "docs/guides/"+file, "`TF_DATA_DIR`", "`.terraform`", "`k0rdent-provider`",
			"writable", "reservation")
	}
	// The provider refuses a shared path. It has no fallback directory. See
	// TestAccGeneratedCreate_PlansInGroupWritableDirectory for the errors.
	page := requirePageText(t, root, "docs/guides/upgrade-to-0-2.md", "Could not reserve the derived create ID",
		"Could not check the derived create before deleting", "export TF_DATA_DIR=", "chmod go-w", "terraform init")
	if strings.Contains(page, "warns when it switches") {
		t.Error("the 0.2 upgrade guide promises a fallback directory the provider doesn't have")
	}
}
