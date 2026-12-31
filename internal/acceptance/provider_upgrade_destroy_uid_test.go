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

	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
)

func TestUpgradeFallbackDestroyChecksTheCreateUID(t *testing.T) {
	const child = "UPGRADE_DESTROY_UID_FIXTURE"
	if uid := os.Getenv(child); uid != "" {
		runUpgradeDestroyFixture(t, uid)
		return
	}
	t.Parallel()
	for _, tc := range []struct {
		name, uid string
		deletes   bool
	}{
		{"owned", sweptUID, true},
		{"replacement", foreignUID, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestUpgradeFallbackDestroyChecksTheCreateUID$", "-test.v")
			cmd.Env = append(quietEnviron(), child+"="+tc.uid)
			out, err := cmd.CombinedOutput()
			if err == nil || !strings.Contains(string(out), "fixture stops at the previous plan") {
				t.Fatalf("upgrade did not reach fallback cleanup: %v\n%s", err, out)
			}
			if sent := strings.Contains(string(out), "DELETE reached UID "+tc.uid); sent != tc.deletes {
				t.Fatalf("DELETE reached UID %s = %t, want %t\n%s", tc.uid, sent, tc.deletes, out)
			}
			if tc.deletes && strings.Contains(string(out), "hardware cleanup could not confirm deletion") {
				t.Fatalf("owned cleanup did not verify deletion\n%s", out)
			}
			if !tc.deletes && !strings.Contains(string(out), "the platform answered the create with") {
				t.Fatalf("missing explanation for the refused DELETE\n%s", out)
			}
		})
	}
}

func runUpgradeDestroyFixture(t *testing.T, uid string) {
	t.Helper()
	t.Setenv(realapi.HardwareSweepNames, "")
	root := t.TempDir()
	stub := filepath.Join(root, "terraform")
	writeUpgradeDestroyStub(t, stub)
	up := upgradeRun{previous: "0.1.0", landscape: landscapeHardware, walkthrough: root, vars: func(string) tfvars {
		return tfvars{Values: map[string]any{"prefix": "up", "region": "east", "project": "demo"}}
	}}
	var reads atomic.Int32
	var deleted atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/auth/token"):
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"access_token":"fixture","expires_in":900,"token_type":"Bearer"}`)
		case r.Method == http.MethodPost && r.URL.Path == strings.TrimSuffix(up.clusterPath(), "/up-walkthrough"):
			w.WriteHeader(http.StatusCreated)
			fmt.Fprintf(w, `{"id":"up-walkthrough","uid":%q}`, sweptUID)
		case r.Method == http.MethodGet && r.URL.Path == up.clusterPath():
			if deleted.Load() {
				answerCluster(t, w, "", "")
				return
			}
			current := uid
			if reads.Add(1) == 1 {
				current = sweptUID
			}
			answerCluster(t, w, current, "active")
		case r.Method == http.MethodDelete && r.URL.Path == up.clusterPath():
			deleted.Store(true)
			t.Logf("DELETE reached UID %s", uid)
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(server.Close)
	t.Setenv("TF_ACC_TERRAFORM_PATH", stub)
	setSweepWireEnv(t, server.URL)
	t.Setenv("UPGRADE_DESTROY_FIXTURE_PATH", up.clusterPath())
	walkthrough := filepath.Join(root, changedWalkthrough)
	if err := os.Mkdir(walkthrough, 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(walkthrough, "main.tf"), `version = "0.1.0"`)
	up.walkthroughCase(t, changedWalkthrough, nil, new(bool))
}

func writeUpgradeDestroyStub(t *testing.T, path string) {
	t.Helper()
	const script = `#!/bin/sh
set -eu
case "$1" in
init) ;;
apply) curl -fsS -X POST -d '{}' "$K0RDENT_ENDPOINT${UPGRADE_DESTROY_FIXTURE_PATH%/*}" ;;
plan) echo "fixture stops at the previous plan" >&2; exit 23 ;;
destroy) curl -sS --fail-with-body -X DELETE "$K0RDENT_ENDPOINT$UPGRADE_DESTROY_FIXTURE_PATH" ;;
*) exit 99 ;;
esac
`
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
}
