package acceptance

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

const seedQuotaCase = "K0RDENT_TEST_SEED_QUOTA_CASE"

// deletedOne is the row a run's own accepted cluster delete leaves.
var deletedOne = pipelineRequest{method: http.MethodDelete, path: clusterCollection + "/one", status: http.StatusAccepted}

func seedQuotaRun(t *testing.T, handle http.HandlerFunc, before ...pipelineRequest) *pipelineRun {
	t.Helper()
	api := stubClusterSeedAPI(t, handle)
	return &pipelineRun{client: api.client, cliRun: &cliRun{t: t}, name: "one", path: clusterCollection + "/one",
		mintToken: api.token, recorder: &pipelineRecorder{endpoint: api.endpoint, rows: before}, owned: map[string]bool{}}
}

func writeSeedRefusal(t *testing.T, w http.ResponseWriter, reason string) {
	t.Helper()
	w.WriteHeader(http.StatusConflict)
	if _, err := fmt.Fprintf(w, `{"error":{"code":409,"reason":%q,"message":"refused"}}`, reason); err != nil {
		t.Error(err)
	}
}

func TestSeedWaitsForADeletedClustersQuota(t *testing.T) {
	t.Parallel()
	posts := 0
	p := seedQuotaRun(t, func(w http.ResponseWriter, _ *http.Request) {
		if posts++; posts <= 2 {
			writeSeedRefusal(t, w, "QUOTA_EXCEEDED")
			return
		}
		w.WriteHeader(http.StatusCreated)
		if _, err := w.Write([]byte(`{"uid":"one"}`)); err != nil {
			t.Error(err)
		}
	}, deletedOne)
	raw := p.sendSeed(map[string]any{"id": "one"}, time.Minute, time.Millisecond)
	if string(raw) != `{"uid":"one"}` || posts != 3 || p.recorder.refusedSeedCount() != 2 {
		t.Fatalf("answer %s after %d creates with %d refused, want the third create's answer and 2 refused", raw, posts, p.recorder.refusedSeedCount())
	}
	// Quota rejections create no clusters, so the test excludes those requests from
	// its create count.
	for range posts {
		p.recorder.rows = append(p.recorder.rows, pipelineRequest{method: http.MethodPost, path: clusterCollection})
	}
	p.requireCreates(1)
}

// Each refusal ends its test, so it runs in a child process.
func TestSeedStopsOnOtherRefusals(t *testing.T) {
	t.Parallel()
	refusedDelete := deletedOne
	refusedDelete.status = http.StatusConflict
	cases := map[string]struct {
		reason string
		before []pipelineRequest
		resent bool
	}{
		"quota-stays-full":     {"QUOTA_EXCEEDED", []pipelineRequest{deletedOne}, true},
		"quota-without-delete": {"QUOTA_EXCEEDED", nil, false},
		"quota-refused-delete": {"QUOTA_EXCEEDED", []pipelineRequest{refusedDelete}, false},
		"another-reason":       {"ALREADY_EXISTS", []pipelineRequest{deletedOne}, false},
	}
	if name := os.Getenv(seedQuotaCase); name != "" {
		tc, posts := cases[name], 0
		p := seedQuotaRun(t, func(w http.ResponseWriter, _ *http.Request) {
			posts++
			t.Logf("create %d sent", posts)
			writeSeedRefusal(t, w, tc.reason)
		}, tc.before...)
		p.sendSeed(map[string]any{"id": "one"}, 200*time.Millisecond, 50*time.Millisecond)
		return
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			out := failedChild(t, "TestSeedStopsOnOtherRefusals", seedQuotaCase+"="+name)
			if !strings.Contains(out, "the fixture create answered 409") {
				t.Fatalf("the refused seed didn't report the platform's answer:\n%s", out)
			}
			if got := strings.Contains(out, "create 2 sent"); got != tc.resent {
				t.Errorf("sent again = %t, want %t:\n%s", got, tc.resent, out)
			}
		})
	}
}

// failedChild runs one test of this package in a child process, which must
// fail, and returns its output.
func failedChild(t *testing.T, name string, env ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+name+"$", "-test.v", "-test.timeout=1m")
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		t.Fatalf("the child test ended with %v, want it failed:\n%s", err, out)
	}
	return string(out)
}

func TestQuotaWaitHasItsOwnSetting(t *testing.T) {
	t.Setenv(realConfirm, "fixture")
	t.Setenv("ACC_REAL_PIPELINE_WAIT_SECONDS", "60")
	if got := quotaWait(t); got != seedQuotaWait {
		t.Errorf("with a short operation limit, a create waits %s for quota, want %s", got, seedQuotaWait)
	}
	t.Setenv("ACC_REAL_PIPELINE_QUOTA_WAIT", "90m")
	if got := quotaWait(t); got != 90*time.Minute {
		t.Errorf("a create waits %s for quota, want the 90 minutes that are set", got)
	}
}
