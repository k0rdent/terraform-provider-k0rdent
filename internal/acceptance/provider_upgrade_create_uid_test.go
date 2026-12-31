package acceptance

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

func TestUpgradeRefusesReplacementAfterTheOwnershipCheck(t *testing.T) {
	const child = "UPGRADE_CREATE_UID_FIXTURE"
	const created = "00000000-0000-4000-8000-000000000001"
	const replacement = "00000000-0000-4000-8000-000000000002"
	if os.Getenv(child) == "1" {
		up := upgradeRun{vars: func(string) tfvars {
			return tfvars{Values: map[string]any{"prefix": "up", "region": "east", "project": "demo"}}
		}}
		var reads atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/auth/token") {
				fmt.Fprint(w, `{"access_token":"fixture","expires_in":900,"token_type":"Bearer"}`)
				return
			}
			if r.Method != http.MethodGet || r.URL.Path != up.clusterPath() {
				t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			uid := created
			if reads.Add(1) > 1 {
				uid = replacement
			}
			fmt.Fprintf(w, `{"uid":%q,"nodePools":[{"id":"workers","nodeCount":1}]}`, uid)
		}))
		t.Cleanup(server.Close)
		dir := t.TempDir()
		stub := filepath.Join(dir, "terraform")
		write := fmt.Sprintf("#!/bin/sh\nprintf '%%s' '%s'\n",
			`{"format_version":"1.0","values":{"root_module":{"resources":[{"address":"k0rdent_kubernetes_cluster.walkthrough","values":{"id":"up-walkthrough","region":"east","project":"demo","node_pool":{"workers":{}}}}]}}}`)
		if err := os.WriteFile(stub, []byte(write), 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv(provider.EnvVar("ENDPOINT"), server.URL)
		t.Setenv("TF_ACC_TERRAFORM_PATH", stub)
		uid := created
		w := walkthroughDir{t: t, dir: dir, madeUID: &uid}
		w.requireMade(up.clusterPath())
		t.Logf("upgrade accepted UID %s", clusterMadeByPrevious(t, up, w).madeUID)
		return
	}

	t.Parallel()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestUpgradeRefusesReplacementAfterTheOwnershipCheck$", "-test.v")
	cmd.Env = append(quietEnviron(), child+"=1")
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "the platform answered the create with") ||
		!strings.Contains(string(out), replacement) || strings.Contains(string(out), "upgrade accepted") {
		t.Fatalf("upgrade must refuse the replacement after the first read: %v\n%s", err, out)
	}
}
