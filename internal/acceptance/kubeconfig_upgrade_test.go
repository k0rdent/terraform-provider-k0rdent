package acceptance

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestAccKubeconfig_UpgradeMetadata(t *testing.T) {
	if os.Getenv("UPGRADE_TEST") == "" || os.Getenv("TF_ACC") == "" {
		t.Log("not run: UPGRADE_TEST=1 and TF_ACC=1 run the previous-release test")
		return
	}
	fakeOnly(t, "changes the simulated kubeconfig routes")
	t.Setenv("TF_CLI_CONFIG_FILE", mirrorRelease(t, "0.1.0"))
	t.Setenv("TF_PLUGIN_CACHE_DIR", "")
	const name = "acc-kubeconfig-upgrade"
	seed := walkthroughDir{t: t, name: t.Name(), dir: t.TempDir()}
	writeFile(t, filepath.Join(seed.dir, "main.tf"), requirePrevious(candidateVersion)+clusterConfig(name, 2))
	seed.run("init", "-input=false")
	t.Cleanup(func() { seed.run("destroy", "-auto-approve", "-input=false") })
	seed.run("apply", "-auto-approve", "-input=false")
	for _, version := range []string{"0.1.0", candidateVersion} {
		for _, removed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/removed-%t", version, removed), func(t *testing.T) {
				checkMetadataUpgrade(t, version, name, removed)
			})
		}
	}
}

func checkMetadataUpgrade(t *testing.T, version, name string, removed bool) {
	var lists, downloads atomic.Int32
	c := &cliRun{t: t, env: quietEnviron()}
	proxyClusterRequests(t, c, nil, func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case clusterAPIPath(name) + "/kubeconfigs":
			lists.Add(1)
			if !removed {
				return false
			}
			http.NotFound(w, r)
			return true
		case clusterAPIPath(name) + "/kubeconfig":
			if downloads.Add(1) != 1 {
				return false
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"error":{"code":404,"message":"cluster has no kubeconfig","requestId":"retry-read"}}`)
			return true
		}
		return false
	})
	run := walkthroughDir{t: t, name: t.Name(), dir: t.TempDir(), env: c.env}
	main := filepath.Join(run.dir, "main.tf")
	writeFile(t, main, requirePrevious(version)+fmt.Sprintf(`
data "k0rdent_cluster_kubeconfig" "metadata" {
  cluster_id = %q
}
`, name))
	run.run("init", "-input=false")
	out, err := run.try("plan", "-input=false")
	if (err != nil) != removed || lists.Load() == 0 {
		t.Fatalf("metadata requests %d, error %v: %s", lists.Load(), err, out)
	}
	if removed && version == candidateVersion && !strings.Contains(string(out), "issued_for") {
		t.Fatal("missing migration advice")
	}
	if downloads.Load() != 0 {
		t.Fatal("metadata lookup downloaded a kubeconfig")
	}
	lists.Store(0)
	writeFile(t, main, requirePrevious(version)+fmt.Sprintf(`
ephemeral "k0rdent_cluster_kubeconfig" "download" {
  cluster_id = %q
  lifecycle {
    postcondition {
      condition     = yamldecode(self.raw)["current-context"] == self.cluster_id
      error_message = "Wrong kubeconfig context."
    }
  }
}
`, name))
	run.run("plan", "-input=false")
	t.Logf("download attempts %d, metadata requests %d", downloads.Load(), lists.Load())
	wantLists := int32(0)
	if version == "0.1.0" {
		wantLists = 1
	}
	if downloads.Load() != 2 || lists.Load() != wantLists {
		t.Fatal("unexpected retry or metadata count")
	}
}
