package acceptance

import (
	"errors"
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
	"time"

	tfjson "github.com/hashicorp/terraform-json"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

func TestUpgradeNothingLeftWaitsForCreate(t *testing.T) {
	if runtime.GOOS == "windows" {
		skipTest(t, "the CLI stub uses /bin/sh")
	}
	t.Setenv("UPGRADE_REAL", "1")
	t.Setenv("ACC_REAL_PIPELINE_WAIT_SECONDS", "1")
	for _, state := range []string{"active", "absent"} {
		t.Run(state, func(t *testing.T) {
			upgradeNothingLeftWithCreate(t, landscapeHardware, state, time.Millisecond, 2)
		})
	}
	t.Run("never settles", func(t *testing.T) {
		upgradeNothingLeftWithCreate(t, landscapeHardware, "creating", time.Second, 1)
	})
	t.Run("no state", func(t *testing.T) {
		upgradeNothingLeftWithCreate(t, landscapeHardware, "", time.Second, 1)
	})
	t.Run("unrecognized state after creating", func(t *testing.T) {
		upgradeNothingLeftWithCreate(t, landscapeHardware, "reconciling", 350*time.Millisecond, 2)
	})
	t.Run("refused reads leave it creating", func(t *testing.T) {
		upgradeNothingLeftWithCreate(t, landscapeHardware, "forbidden", time.Millisecond, 1+refusedReadLimit)
	})
	for _, landscape := range []string{landscapeFake, landscapeKind} {
		t.Run(landscape, func(t *testing.T) {
			upgradeNothingLeftWithCreate(t, landscape, "creating", time.Millisecond, 0)
		})
	}
}

func upgradeNothingLeftWithCreate(t *testing.T, landscape, state string, pause time.Duration, wantReads int) {
	t.Helper()
	root := t.TempDir()
	stub := filepath.Join(root, "terraform")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\nset -eu\ntest \"$1\" = destroy\nprintf 'destroy\\n' >> calls\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TF_ACC_TERRAFORM_PATH", stub)
	t.Setenv(provider.EnvVar("ENDPOINT"), "https://upgrade.example")
	oldHTTP, oldPause := harnessHTTP, landscapePause
	t.Cleanup(func() { harnessHTTP, landscapePause = oldHTTP, oldPause })
	landscapePause = pause
	up := upgradeRun{landscape: landscape, vars: func(string) tfvars {
		return tfvars{Values: map[string]any{"prefix": "up", "region": "east", "project": "demo"}}
	}}
	calls := filepath.Join(root, "calls")
	reads := 0
	start := time.Now()
	harnessHTTP = &http.Client{Transport: capacityRoundTrip(func(r *http.Request) (*http.Response, error) {
		status, body := http.StatusOK, `{"access_token":"fixture","expires_in":900,"token_type":"Bearer"}`
		switch r.Method + " " + r.URL.Path {
		case "POST /v1/regions/global/auth/token":
		case "GET " + up.clusterPath():
			status, body = upgradeCreatingResponse(t, calls, state, wantReads, &reads, start)
		default:
			t.Fatalf("unexpected upgrade request: %s %s", r.Method, r.URL.Path)
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": {"application/json"}}}, nil
	})}
	err := up.confirmNothingLeft(t, walkthroughDir{t: t, dir: root, madeUID: new(string)}, errors.New("create failed"))
	if landscape == landscapeHardware && state != "active" && state != "absent" {
		if !errors.Is(err, errLeftCreating) || !strings.Contains(err.Error(), "up-walkthrough (UID fixture, project demo, region east)") {
			t.Errorf("the cleanup returned %v, want the cluster named and left", err)
		}
		if _, statErr := os.Stat(calls); !os.IsNotExist(statErr) || reads != wantReads {
			t.Errorf("destroyed a cluster that's still creating, or read it %d times, want %d: %v", reads, wantReads, statErr)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	trace, err := os.ReadFile(calls)
	if err != nil || string(trace) != "destroy\n" || reads != wantReads {
		t.Errorf("got %q, %v and %d reads before destroy, want one destroy and %d reads", trace, err, reads, wantReads)
	}
}

func upgradeCreatingResponse(t *testing.T, calls, state string, wantReads int, reads *int, start time.Time) (int, string) {
	t.Helper()
	if _, err := os.Stat(calls); err == nil {
		if *reads != wantReads || (wantReads == 1 && time.Since(start) < 500*time.Millisecond) {
			t.Errorf("destroy ran after %d reads at %s, want %d reads and the create settled or the wait expired", *reads, time.Since(start), wantReads)
		}
		return http.StatusNotFound, pipelineNotFound
	} else if !os.IsNotExist(err) {
		t.Fatal(err)
	}
	(*reads)++
	switch {
	case state == "":
		return http.StatusOK, `{"uid":"fixture"}`
	case *reads == 1 || state == "creating":
		return http.StatusOK, cleanupCreating.body
	case state == "reconciling":
		return http.StatusOK, `{"uid":"fixture","state":"reconciling"}`
	case state == "forbidden":
		return http.StatusForbidden, `{"error":{"code":"FORBIDDEN","message":"no"}}`
	case state == "absent":
		return http.StatusNotFound, pipelineNotFound
	default:
		return http.StatusOK, `{"uid":"fixture","state":"active"}`
	}
}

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
		creating   int32 // reads that find the cluster creating, before any destroy
		wait       string
	}{
		{name: "never settles", fail: "apply configure", cluster: http.StatusNotFound, want: "nothing was destroyed: up-walkthrough (UID held", creating: 1 << 30, wait: "1"},
		{name: "still creating after another failure", fail: "apply configure", cluster: http.StatusNotFound, want: "failed to configure", destroys: 1, creating: 2},
		{name: "before create", fail: "apply configure", cluster: http.StatusNotFound, want: "failed to configure", destroys: 1},
		{name: "killed CLI", fail: "apply killed", cluster: http.StatusNotFound, want: "killed", destroys: 1},
		{name: "failure after create", fail: "apply created", cluster: http.StatusNotFound, want: "Creation complete", destroys: 1},
		{name: "forbidden verification", fail: "apply", cluster: http.StatusForbidden, want: "could not read whether", destroys: 0},
		{name: "nothing left", fail: "apply", cluster: http.StatusNotFound, named: true, want: "exit status 23: fixture apply failed", destroys: 1},
		{name: "leftover still there", fail: "apply", cluster: http.StatusOK, want: "is still there after a destroy", destroys: 2},
		{name: "can't be read after another failure", fail: "apply configure", cluster: http.StatusForbidden, want: "nothing was destroyed: could not read whether", destroys: 0},
		{name: "destroy failed too", fail: "apply destroy", cluster: http.StatusNotFound, want: "Its destroy failed too", destroys: 2},
		{name: "this build failed", fail: "none", cluster: http.StatusNotFound, want: "a refresh under this build moved", destroys: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			calls := filepath.Join(t.TempDir(), "calls")
			var reads atomic.Int32
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.Method + " " + r.URL.Path {
				case "POST /v1/regions/global/auth/token":
					if _, err := w.Write([]byte(`{"access_token":"fixture","expires_in":900,"token_type":"Bearer"}`)); err != nil {
						t.Error(err)
					}
				case "GET /v1/regions/east/projects/demo/compute/clusters/up-walkthrough":
					switch {
					case reads.Add(1) <= tc.creating:
						if trace, err := os.ReadFile(calls); err == nil && strings.Contains(string(trace), "destroy\n") {
							t.Error("the destroy didn't wait for the create")
						}
						answerCluster(t, w, "held", "creating")
					case tc.cluster == http.StatusNotFound:
						answerCluster(t, w, "", "")
					case tc.cluster == http.StatusOK:
						answerCluster(t, w, "held", "active")
					default:
						w.WriteHeader(tc.cluster)
					}
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				}
			}))
			defer api.Close()
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestUpgradeNamesAFailedCreateOnlyWithNothingLeft$", "-test.v")
			cmd.Env = append(quietEnviron(), "TF_ACC=", leftoverChild+"="+tc.fail, leftoverEndpoint+"="+api.URL, leftoverCalls+"="+calls)
			if tc.wait != "" {
				cmd.Env = append(cmd.Env, "UPGRADE_REAL=1", "ACC_REAL_PIPELINE_WAIT_SECONDS="+tc.wait)
			}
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
			if tc.wait == "" && reads.Load() < tc.creating {
				t.Errorf("read the cluster %d times, want at least %d", reads.Load(), tc.creating)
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
				if status == http.StatusForbidden {
					// One without a reason can pass, and is read again.
					if _, err := w.Write([]byte(`{"error":{"code":403,"message":"the role is missing"}}`)); err != nil {
						t.Error(err)
					}
				}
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
