package acceptance

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	tfjson "github.com/hashicorp/terraform-json"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
)

func TestUpgradeWalkthroughContinuesAfterOnlyTheFileStoreFailed(t *testing.T) {
	const child = "UPGRADE_FILE_STORE_TEST"
	if os.Getenv(child) != "" {
		runUpgradeFileStoreFixture(t)
		return
	}
	if runtime.GOOS == "windows" {
		skipTest(t, "the CLI stub uses /bin/sh")
	}
	t.Parallel()
	for _, tc := range []struct {
		name   string
		status int
		next   bool
	}{
		{"only the file store remains", http.StatusNotFound, true},
		{"a cluster may remain", http.StatusOK, false},
		{"read refused", http.StatusForbidden, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			runUpgradeFileStoreChild(t, child, tc.status, tc.next)
		})
	}
}

func runUpgradeFileStoreChild(t *testing.T, child string, status int, next bool) {
	t.Helper()
	var storeRead atomic.Bool
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var body string
		switch {
		case strings.HasSuffix(r.URL.Path, "/auth/token"):
			body = `{"access_token":"fixture","expires_in":900,"token_type":"Bearer"}`
		case strings.Contains(r.URL.Path, "/compute/clusters/up-files-walkthrough") && status != http.StatusNotFound:
			w.WriteHeader(status)
			body = `{"id":"up-files-walkthrough","state":"active","nodePools":[]}`
		case strings.HasSuffix(r.URL.Path, "/storage/file-stores/up-files-walkthrough"):
			storeRead.Store(true)
			body = `{"id":"up-files-walkthrough","state":"failed"}`
		default:
			w.WriteHeader(http.StatusNotFound)
			body = sweepNotFound
		}
		if _, err := io.WriteString(w, body); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(api.Close)
	dir := t.TempDir()
	list, calls := filepath.Join(dir, "sweep"), filepath.Join(dir, "calls")
	if err := realapi.StartHardwareSweep(list, "file-store-test", api.URL); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestUpgradeWalkthroughContinuesAfterOnlyTheFileStoreFailed$", "-test.v")
	cmd.Env = append(quietEnviron(), "TF_ACC=", child+"=1", "UPGRADE_FILE_STORE_CALLS="+calls,
		realapi.HardwareSweepNames+"="+list, realapi.HardwareSweepRun+"=file-store-test",
		provider.EnvVar("ENDPOINT")+"="+api.URL, provider.EnvVar("CLIENT_ID")+"=fixture", provider.EnvVar("CLIENT_SECRET")+"=fixture",
		provider.EnvVar("API_KEY")+"=", provider.EnvVar("REGION")+"=east", provider.EnvVar("PROJECT")+"=demo")
	out, err := cmd.CombinedOutput()
	exit, ok := errors.AsType[*exec.ExitError](err)
	if !ok || exit.ExitCode() != 1 {
		t.Fatalf("the walkthrough should fail: %v\n%s", err, out)
	}
	trace, err := os.ReadFile(calls)
	if err != nil {
		t.Fatalf("read the CLI calls: %v\n%s", err, out)
	}
	if next {
		const want = realapi.WalkthroughFileStoreFailure + `file store "up-files-walkthrough"`
		if !strings.Contains(string(out), want) || !storeRead.Load() ||
			!strings.Contains(string(trace), "next up apply") || !strings.Contains(string(trace), "next up destroy") {
			t.Errorf("the file store stopped a directory using its own network: %s\n%s", trace, out)
		}
	} else if strings.Contains(string(trace), "next ") || strings.Contains(string(out), realapi.WalkthroughFileStoreFailure) {
		t.Errorf("an unconfirmed cleanup let a directory start: %s\n%s", trace, out)
	}
}

func runUpgradeFileStoreFixture(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	stub := filepath.Join(dir, "terraform")
	const cli = `#!/bin/sh
set -eu
dir=${PWD##*/}
prefix=$(sed -n 's/^prefix = "\([^"]*\)".*/\1/p' terraform.tfvars)
printf '%s %s %s\n' "$dir" "$prefix" "$1" >> "$UPGRADE_FILE_STORE_CALLS"
network="${UPGRADE_FILE_STORE_CALLS%/*}/$prefix-network"
case "$dir/$1" in
full-everything/apply)
  : > "$network"
  printf 'Error: Could not create the file store\n\n  with k0rdent_file_store.this,\n  on main.tf line 1.\n' >&2
  exit 1 ;;
full-everything/destroy) ;;
next/apply) test ! -f "$network" ;;
next/destroy|*/init|*/plan) ;;
*/show) printf '%s\n' '{"format_version":"1.0","prior_state":{"format_version":"1.0","values":{"root_module":{}}}}' ;;
*) exit 99 ;;
esac
`
	if err := os.WriteFile(stub, []byte(cli), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TF_ACC_TERRAFORM_PATH", stub)
	t.Setenv("UPGRADE_INIT_TIMEOUT", "")
	up := upgradeRun{previous: "0.1.0", landscape: landscapeHardware, prefix: "up", walkthrough: dir,
		dirs: []string{"full-everything", "next"}, vars: func(string) tfvars {
			return tfvars{Values: map[string]any{"prefix": "up", "region": "east", "project": "demo"}}
		},
	}
	for _, name := range []string{"full", "next"} {
		path := filepath.Join(dir, name)
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
		main := fmt.Sprintf("version = %q", up.previous)
		if name == "full" {
			main += `
resource "k0rdent_instance_group" "this" {
  node_pool = {
    (local.worker_pools[0].id) = {
      size = 1
    }
  }
}
`
		}
		writeFile(t, filepath.Join(path, "main.tf"), main)
		writeFile(t, filepath.Join(path, "terraform.tfvars"), "prefix = \"\"\n")
	}
	up.runWalkthroughs(t, func(*tfjson.State) {})
}
