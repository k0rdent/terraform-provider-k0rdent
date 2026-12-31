package acceptance

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
)

const fallbackEndpoint = "UPGRADE_FALLBACK_FIXTURE_ENDPOINT"
const fallbackNetwork = "/v1/regions/east/projects/demo/networking/networks/up-walkthrough"

func TestHardwareUpgradeFallbackChecksTheCreateUID(t *testing.T) {
	if address := os.Getenv(fallbackEndpoint); address != "" {
		hardwareUpgradeWithFallback(t, address)
		return
	}
	if runtime.GOOS == "windows" {
		skipTest(t, "the CLI fixture uses a shell")
	}
	t.Parallel()
	for _, tc := range []struct {
		name, uid string
		writes    int32
		leave     bool
	}{
		{"owned", sweptUID, 1, false},
		{"replaced", foreignUID, 0, false},
		{"absent from state", sweptUID, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var writes atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "POST /v1/regions/global/auth/token":
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprint(w, `{"access_token":"fixture","expires_in":900,"token_type":"Bearer"}`)
				case "POST /v1/regions/east/projects/demo/networking/networks":
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusCreated)
					_, _ = fmt.Fprintf(w, `{"id":"up-walkthrough","uid":%q,"state":"active"}`, sweptUID)
				case "GET " + fallbackNetwork:
					if writes.Load() != 0 {
						answerCluster(t, w, "", "")
						return
					}
					answerCluster(t, w, tc.uid, "active")
				case "GET /v1/regions/east/projects/demo/compute/clusters/up-walkthrough":
					answerCluster(t, w, "", "")
				case "DELETE " + fallbackNetwork:
					writes.Add(1)
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected API request %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestHardwareUpgradeFallbackChecksTheCreateUID$", "-test.v")
			cmd.Env = append(quietEnviron(), "TF_ACC=", fallbackEndpoint+"="+server.URL)
			if tc.leave {
				cmd.Env = append(cmd.Env, "UPGRADE_FALLBACK_FIXTURE_LEAVE=1")
			}
			out, err := cmd.CombinedOutput()
			if err == nil || !strings.Contains(string(out), "fixture apply failed") || writes.Load() != tc.writes {
				t.Fatalf("fallback sent %d deletes, want %d. Child exit: %v\n%s", writes.Load(), tc.writes, err, out)
			}
			if tc.leave && !strings.Contains(string(out), "hardware cleanup could not confirm deletion") {
				t.Fatalf("the CLI reported success with an object outside state, and cleanup did not report it:\n%s", out)
			}
		})
	}
}

func hardwareUpgradeWithFallback(t *testing.T, address string) {
	root := t.TempDir()
	stub := filepath.Join(root, "terraform")
	const script = `#!/bin/sh
set -eu
path=/v1/regions/east/projects/demo/networking/networks
case "$1" in
  apply)
    curl -fsS -X POST -H "Content-Type: application/json" -d '{"id":"up-walkthrough"}' "$K0RDENT_ENDPOINT$path"
    echo "fixture apply failed"
    exit 1 ;;
  destroy)
    test "${UPGRADE_FALLBACK_FIXTURE_LEAVE:-}" != 1 || exit 0
    curl -fsS -X DELETE "$K0RDENT_ENDPOINT$path/up-walkthrough" ;;
esac
`
	if err := os.WriteFile(stub, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TF_ACC_TERRAFORM_PATH", stub)
	t.Setenv("UPGRADE_REAL", "1")
	setSweepWireEnv(t, address)
	const dir = "network"
	walk := filepath.Join(root, dir)
	if err := os.Mkdir(walk, 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(walk, "main.tf"), `version = "0.1.0"`)
	up := upgradeRun{
		previous: "0.1.0", landscape: landscapeHardware, walkthrough: root, dirs: []string{dir},
		vars: func(string) tfvars {
			return tfvars{Values: map[string]any{"prefix": "up", "region": "east", "project": "demo"}}
		},
	}
	up.runWalkthroughs(t, nil)
}
