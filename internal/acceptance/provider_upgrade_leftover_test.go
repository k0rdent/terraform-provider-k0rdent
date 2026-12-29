package acceptance

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	tfjson "github.com/hashicorp/terraform-json"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

const (
	leftoverChild    = "UPGRADE_LEFTOVER_FAIL"
	leftoverEndpoint = "UPGRADE_LEFTOVER_ENDPOINT"
	leftoverCalls    = "UPGRADE_LEFTOVER_CALLS"
)

// TestUpgradeNamesAFailedCreateOnlyWithNothingLeft checks that the retry
// message appears only if the previous release failed to create its cluster and
// the platform confirms the cluster is absent.
func TestUpgradeNamesAFailedCreateOnlyWithNothingLeft(t *testing.T) {
	if runtime.GOOS == "windows" {
		skipTest(t, "the CLI stub uses /bin/sh")
	}
	if os.Getenv(leftoverChild) != "" {
		upgradeWithAFailingCLI(t)
		return
	}
	t.Parallel()
	for _, tc := range []struct {
		name, fail string
		cluster    int
		named      bool
		want       string
		destroys   int
	}{
		{name: "before create", fail: "apply configure", cluster: http.StatusNotFound, want: "failed to configure", destroys: 1},
		{name: "killed CLI", fail: "apply killed", cluster: http.StatusNotFound, want: "killed", destroys: 1},
		{name: "failure after create", fail: "apply created", cluster: http.StatusNotFound, want: "Creation complete", destroys: 1},
		{name: "forbidden verification", fail: "apply", cluster: http.StatusForbidden, want: "not allowed", destroys: 2},
		{name: "nothing left", fail: "apply", cluster: http.StatusNotFound, named: true, want: "exit status 23: fixture apply failed", destroys: 1},
		{name: "leftover still there", fail: "apply", cluster: http.StatusOK, want: "is still there after a destroy", destroys: 2},
		{name: "leftover can't be read", fail: "apply", cluster: http.StatusForbidden, want: "is still there after a destroy", destroys: 2},
		{name: "destroy failed too", fail: "apply destroy", cluster: http.StatusNotFound, want: "Its destroy failed too", destroys: 2},
		{name: "this build failed", fail: "none", cluster: http.StatusNotFound, want: "a refresh under this build moved", destroys: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.Method + " " + r.URL.Path {
				case "POST /v1/regions/global/auth/token":
					if _, err := w.Write([]byte(`{"access_token":"fixture","expires_in":900,"token_type":"Bearer"}`)); err != nil {
						t.Error(err)
					}
				case "GET /v1/regions/east/projects/demo/compute/clusters/up-walkthrough":
					if tc.cluster == http.StatusNotFound {
						answerCluster(t, w, "", "")
					} else {
						w.WriteHeader(tc.cluster)
					}
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				}
			}))
			defer api.Close()
			calls := filepath.Join(t.TempDir(), "calls")
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestUpgradeNamesAFailedCreateOnlyWithNothingLeft$", "-test.v")
			cmd.Env = append(quietEnviron(), "TF_ACC=", leftoverChild+"="+tc.fail, leftoverEndpoint+"="+api.URL, leftoverCalls+"="+calls)
			out, err := cmd.CombinedOutput()
			var exited *exec.ExitError
			if !errors.As(err, &exited) || exited.ExitCode() != 1 {
				t.Fatalf("the upgrade exited with %v, want 1\n%s", err, out)
			}
			_, named, found := strings.Cut(string(out), testmatrix.PreviousReleaseCreateFailed)
			if found != tc.named || strings.Contains(string(out), "may still be there") && tc.named {
				t.Errorf("named a failed create = %t, want %t\n%s", found, tc.named, out)
			}
			said := string(out)
			if tc.named {
				said, _, _ = strings.Cut(named, "\n")
			}
			if !strings.Contains(said, tc.want) {
				t.Errorf("missing %q in %q\n%s", tc.want, said, out)
			}
			trace, err := os.ReadFile(calls)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Count(string(trace), "destroy\n"); got != tc.destroys {
				t.Errorf("destroyed %d times, want %d: %q", got, tc.destroys, trace)
			}
		})
	}
}

func upgradeWithAFailingCLI(t *testing.T) {
	root := t.TempDir()
	stub := filepath.Join(root, "terraform")
	const script = `#!/bin/sh
printf '%s\n' "$1" >> "$UPGRADE_LEFTOVER_CALLS"
case "$1:$UPGRADE_LEFTOVER_FAIL" in
 apply:*configure) echo "failed to configure provider"; exit 1 ;;
 apply:*killed) kill -KILL $$ ;;
 apply:*created) echo "k0rdent_kubernetes_cluster.walkthrough: Creation complete after 1s"; exit 1 ;;
esac
case " $UPGRADE_LEFTOVER_FAIL " in
  *" $1 "*) echo "fixture $1 failed"; echo "k0rdent_kubernetes_cluster.this: Creating..."; exit 23 ;;
esac
if [ "$1" = show ]; then
  printf '%s\n' '{"format_version":"1.0","prior_state":{"format_version":"1.0","values":{"root_module":{}}}}'
fi
`
	if err := os.WriteFile(stub, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TF_ACC_TERRAFORM_PATH", stub)
	t.Setenv("UPGRADE_INIT_TIMEOUT", "")
	t.Setenv(provider.EnvVar("ENDPOINT"), os.Getenv(leftoverEndpoint))
	landscapePause = time.Millisecond
	if err := os.Mkdir(filepath.Join(root, changedWalkthrough), 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(root, changedWalkthrough, "main.tf"), `version = "0.1.0"`)
	up := upgradeRun{
		previous: "0.1.0", landscape: landscapeHardware, walkthrough: root, dirs: []string{changedWalkthrough},
		vars: func(string) tfvars {
			return tfvars{Values: map[string]any{"prefix": "up", "region": "east", "project": "demo"}}
		},
		change: upgradeChange{testmatrix.UpgradeWorkflowCase, func(t *testing.T, _ upgradeRun, _ walkthroughDir) {
			t.Error("this build changed a cluster its own plan didn't match")
		}},
	}
	up.runWalkthroughs(t, func(*tfjson.State) {})
}

func TestUpgradeRenewsDuringAbsence(t *testing.T) {
	old := landscapePause
	landscapePause = 0
	t.Cleanup(func() { landscapePause = old })
	for _, status := range []int{http.StatusForbidden, http.StatusUnauthorized} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			mints, reads := 0, 0
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodPost {
					mints++
					token := "first"
					if mints == 2 {
						token = "second"
					}
					if _, err := w.Write([]byte(`{"access_token":"` + token + `","token_type":"Bearer","expires_in":900}`)); err != nil {
						t.Error(err)
					}
					return
				}
				reads++
				if r.Header.Get("Authorization") == "Bearer second" {
					answerCluster(t, w, "", "")
					return
				}
				w.WriteHeader(status)
			}))
			t.Setenv("K0RDENT_ENDPOINT", api.URL)
			got, _ := landscapeAnswer(t, "/v1/regions/east/projects/demo/compute/clusters/up-walkthrough", http.StatusNotFound)
			api.Close()
			if status == http.StatusForbidden && (got != status || reads != 1) || status == http.StatusUnauthorized && (got != 404 || mints != 2) {
				t.Errorf("after %d: got %d with %d reads and %d mints", status, got, reads, mints)
			}
		})
	}
}

func TestReusedNameWaitLimit(t *testing.T) {
	t.Parallel()
	if seedQuotaWait != 2*time.Hour {
		t.Errorf("replacement quota wait %s, want two hours", seedQuotaWait)
	}
}

func TestHardwareUpgradeDeadline(t *testing.T) {
	t.Setenv(realConfirm, "")
	t.Setenv("UPGRADE_REAL", "1")
	t.Setenv("ACC_REAL_PIPELINE_CREATE_TIMEOUT", "4h")
	t.Setenv("ACC_REAL_PIPELINE_WAIT_SECONDS", "14400")
	if got := realOr("ACC_REAL_PIPELINE_CREATE_TIMEOUT", "10m"); got != "4h" {
		t.Errorf("upgrade adoption timeout %s", got)
	}
	if left := time.Until(pipelineDeadline(t)); left < 4*time.Hour-time.Second || left > 4*time.Hour {
		t.Errorf("upgrade deadline %s", left)
	}
	old := landscapePause
	landscapePause = 0
	t.Cleanup(func() { landscapePause = old })
	reads := 0
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			if _, err := w.Write([]byte(`{"access_token":"fixture","expires_in":900,"token_type":"Bearer"}`)); err != nil {
				t.Error(err)
			}
			return
		}
		reads++
		if reads > 60 {
			answerCluster(t, w, "", "")
		}
	}))
	defer api.Close()
	t.Setenv("K0RDENT_ENDPOINT", api.URL)
	if got, _ := landscapeAnswer(t, "/v1/regions/east/projects/demo/compute/clusters/up-walkthrough", http.StatusNotFound); got != 404 {
		t.Errorf("stopped polling before the operation deadline after %d reads", reads)
	}
}
