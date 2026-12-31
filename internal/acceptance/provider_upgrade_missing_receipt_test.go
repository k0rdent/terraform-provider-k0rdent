package acceptance

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

func TestUpgradeFallbackReportsMissingCreateReceipt(t *testing.T) {
	path := clusterCollection + "/fixture"
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != path {
			t.Errorf("cleanup sent %s %s to the platform", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		answerCluster(t, w, sweptUID, "active")
	}))
	t.Cleanup(api.Close)
	dir := t.TempDir()
	cli := filepath.Join(dir, "terraform")
	writeUpgradeDestroyStub(t, cli)
	t.Setenv("TF_ACC_TERRAFORM_PATH", cli)
	t.Setenv(provider.EnvVar("ENDPOINT"), api.URL)
	t.Setenv("UPGRADE_DESTROY_FIXTURE_PATH", path)
	w := walkthroughDir{t: t, dir: dir}
	out, err := w.tryCleanupDestroy(landscapeHardware)
	if err == nil || !strings.Contains(string(out), "no create response recorded its UID") ||
		!strings.Contains(string(out), sweptUID) || !strings.Contains(string(out), "Check the platform's create records") {
		t.Fatalf("cleanup for a missing receipt should name the UID and how to verify it: %v\n%s", err, out)
	}
}
