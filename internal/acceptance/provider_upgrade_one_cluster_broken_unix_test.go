//go:build unix

package acceptance

import (
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/hardwareturn"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

const oldClusterFailure = "OLD_CLUSTER_FAIL"

func failOldCluster(t *testing.T, _ *oldCluster) {
	t.Helper()
	t.Fatal("failed on purpose")
}

const oldClusterReplayChild = "OLD_CLUSTER_REPLAY_CHILD"

func TestOldClusterSavedDestroyRefusesWrites(t *testing.T) {
	if os.Getenv(oldClusterReplayChild) != "" {
		oldClusterReplayWithStub(t)
		return
	}
	t.Parallel()
	for _, mode := range []string{"clean", "silent", "write", "write-and-fail"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			api := oldClusterTestPlatform(t, "")
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestOldClusterSavedDestroyRefusesWrites$", "-test.v", "-test.timeout=1m")
			cmd.Env = append(quietEnviron(), "TF_ACC=", oldClusterReplayChild+"="+mode, provider.EnvVar("ENDPOINT")+"="+api.URL)
			out, err := cmd.CombinedOutput()
			if mode == "clean" {
				if err != nil {
					t.Fatalf("clean replay failed: %v\n%s", err, out)
				}
				return
			}
			var exited *exec.ExitError
			if !errors.As(err, &exited) || exited.ExitCode() != 1 {
				t.Fatalf("replay exited with %v, want 1\n%s", err, out)
			}
			want := "the saved destroy sent writes: [DELETE " + oldClusterFixturePath + " -> 403]"
			if mode == "silent" {
				want = "returned success before it saw the cluster gone"
			}
			if !strings.Contains(string(out), want) {
				t.Errorf("missing %q\n%s", want, out)
			}
		})
	}
}

func oldClusterReplayWithStub(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	stub := filepath.Join(dir, "terraform")
	const script = `#!/bin/sh
case "$1:$OLD_CLUSTER_REPLAY_CHILD" in
 apply:write*)
   curl --noproxy '*' -sS --max-time 5 -o /dev/null -X DELETE "$K0RDENT_ENDPOINT` + oldClusterFixturePath + `" || exit 90
   if [ "$OLD_CLUSTER_REPLAY_CHILD" = write-and-fail ]; then
     exit 23
   fi
   exit 0 ;;
 apply:clean)
   exec curl --noproxy '*' -sS --max-time 5 -o /dev/null "$K0RDENT_ENDPOINT` + oldClusterFixturePath + `" ;;
 apply:silent|state:*) exit 0 ;;
 *) exit 91 ;;
esac
`
	if err := os.WriteFile(stub, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TF_ACC_TERRAFORM_PATH", stub)
	landscapePause = time.Millisecond
	o := oldCluster{madeByPrevious: madeByPrevious{path: oldClusterFixturePath, madeUID: "owned"}}
	w := walkthroughDir{name: "original", dir: dir, env: quietEnviron()}
	o.destroyFromOldState(t, w)
}

// oldClusterFailures injects failures into tests of the previous release's
// cluster. fails lists the checks expected to fail. Every other check must
// pass.
var oldClusterFailures = map[string]struct {
	broken map[string]func(*testing.T, *oldCluster)
	refuse bool // the runner never has a server for the resize
	// proxy injects platform failures after the resize by intercepting requests to
	// the fake.
	proxy func(*testing.T) map[string]func(*testing.T, *oldCluster)
	fails []string
	says  string
}{
	"no-server-for-the-resize": {
		refuse: true,
		fails:  []string{testmatrix.OldClusterResize, testmatrix.OldClusterMove},
		says:   hardwareturn.ErrRefused.Error(),
	},
	"resize": {
		broken: map[string]func(*testing.T, *oldCluster){testmatrix.OldClusterResize: failOldCluster},
		fails:  []string{testmatrix.OldClusterResize, testmatrix.OldClusterMove},
		says:   "depends on " + testmatrix.OldClusterResize,
	},
	"resize-settles-late": {
		proxy: resizeSettlesLate,
		fails: []string{testmatrix.OldClusterResize, testmatrix.OldClusterMove},
		says:  "depends on " + testmatrix.OldClusterResize,
	},
	// The destroy fails after it has put a token on the cluster. The cleanup
	// still has to destroy it from the state that never had one.
	"destroy-refused": {
		proxy: refusesTheDestroy,
		fails: []string{testmatrix.OldClusterResize, testmatrix.OldClusterMove, testmatrix.OldClusterDestroy, testmatrix.OldClusterOldState},
		says:  "depends on " + testmatrix.OldClusterDestroy,
	},
	"destroy-from-the-new-state": {
		broken: map[string]func(*testing.T, *oldCluster){testmatrix.OldClusterDestroy: failOldCluster},
		fails:  []string{testmatrix.OldClusterDestroy, testmatrix.OldClusterOldState},
		says:   "depends on " + testmatrix.OldClusterDestroy,
	},
}

// newFixtureProxy stands between the run's own recorder and the fake. That
// recorder writes the sweep's list, so this one has no create to report.
func newFixtureProxy(t *testing.T) *pipelineRecorder {
	t.Helper()
	return newPipelineProxy(t, endpoint, hardwareSweepPath() != "", false, nil, func(err error) { t.Error(err) })
}

// resizeSettlesLate puts a proxy before the fake. Once the resize check has
// failed, every cluster read says updating for three seconds, and writes are
// refused.
func resizeSettlesLate(t *testing.T) map[string]func(*testing.T, *oldCluster) {
	t.Helper()
	var until atomic.Int64
	proxy := newFixtureProxy(t)
	proxy.setResponseEdit(func(resp *http.Response) error {
		if path.Dir(resp.Request.URL.Path) != clusterCollection || time.Now().UnixNano() > until.Load() {
			return nil
		}
		if resp.Request.Method != http.MethodGet {
			return pipelineFixtureError(resp, http.StatusConflict, "CONFLICT", "fixture: an operation is running")
		}
		if resp.StatusCode != http.StatusOK {
			return nil
		}
		return editPipelineResponseBody(resp, func(row map[string]any) { row["state"] = "updating" })
	})
	t.Setenv(provider.EnvVar("ENDPOINT"), proxy.endpoint)
	return map[string]func(*testing.T, *oldCluster){testmatrix.OldClusterResize: func(t *testing.T, _ *oldCluster) {
		until.Store(time.Now().Add(3 * time.Second).UnixNano())
		t.Fatal("failed on purpose")
	}}
}

// refusesTheDestroy answers the first delete after the resize check with a 403.
func refusesTheDestroy(t *testing.T) map[string]func(*testing.T, *oldCluster) {
	t.Helper()
	proxy := newFixtureProxy(t)
	t.Setenv(provider.EnvVar("ENDPOINT"), proxy.endpoint)
	return map[string]func(*testing.T, *oldCluster){testmatrix.OldClusterResize: func(t *testing.T, o *oldCluster) {
		proxy.interceptWrite(t, http.MethodDelete, o.path, http.StatusForbidden)
		t.Fatal("failed on purpose")
	}}
}

func TestAccOldCluster_AFailedCheckHidesNoOther(t *testing.T) {
	fakeOnly(t, "it breaks a check on purpose")
	if os.Getenv("UPGRADE_TEST") == "" || os.Getenv("TF_ACC") == "" {
		t.Log("not run: UPGRADE_TEST=1 and TF_ACC=1 run the previous-release test")
		return
	}
	if name := os.Getenv(oldClusterFailure); name != "" {
		broken := oldClusterFailures[name].broken
		if proxy := oldClusterFailures[name].proxy; proxy != nil {
			broken = proxy(t)
		}
		// A proxy is the endpoint of its run, and the list belongs to one endpoint.
		api := os.Getenv(provider.EnvVar("ENDPOINT"))
		if err := realapi.StartHardwareSweep(hardwareSweepPath(), os.Getenv(realapi.HardwareSweepRun), api); err != nil {
			t.Fatal(err)
		}
		runPreviousReleaseCluster(t, broken)
		return
	}
	t.Parallel()
	for name, failure := range oldClusterFailures {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			names := filepath.Join(t.TempDir(), "names")
			env := []string{oldClusterFailure + "=" + name, realapi.HardwareSweepNames + "=" + names,
				realapi.HardwareSweepRun + "=" + sweepFixtureRun}
			if failure.refuse {
				env = append(env, hardwareturn.DirEnv+"="+refuseGrowth(t))
			}
			out := runBrokenChild(t, "TestAccOldCluster_AFailedCheckHidesNoOther", env)
			var checks []string
			for _, check := range testmatrix.OldClusterChecks() {
				checks = append(checks, strings.TrimPrefix(check, testmatrix.PipelineOldClusterTest+"/"))
			}
			parent := strings.TrimSuffix(checks[0], testmatrix.OldClusterWorkflow)
			var fails []string
			for _, check := range failure.fails {
				fails = append(fails, parent+check)
			}
			requireOnlyFailures(t, out, "TestAccOldCluster_AFailedCheckHidesNoOther/", checks, fails)
			if !strings.Contains(out, failure.says) {
				t.Errorf("the output doesn't say %q", failure.says)
			}
			if strings.Contains(out, "may still be there") {
				t.Error("the cleanup left the cluster")
			}
			// The sweep checks the recorded UID before treating a cluster with this name as
			// part of the run.
			swept, err := os.ReadFile(names)
			made := regexp.MustCompile(`the cluster has UID (\S+)`).FindStringSubmatch(out)
			if err != nil || made == nil || !regexp.MustCompile(realapi.SweepUID+"\tcluster\tup-(?:terraform|tofu)-[0-9a-f]{8}-walkthrough\t"+
				regexp.QuoteMeta(made[1]+"\t"+accRegion+"\t"+accProject+"\t-\n")).Match(swept) {
				t.Errorf("the sweep's list lacks the UID of the cluster, reported as %q: %v\n%s", made, err, swept)
			}
			if t.Failed() {
				t.Log(out)
			}
		})
	}
}
