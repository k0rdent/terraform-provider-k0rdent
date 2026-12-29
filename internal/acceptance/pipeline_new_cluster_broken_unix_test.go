//go:build unix

package acceptance

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	tfjson "github.com/hashicorp/terraform-json"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/hardwareturn"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

const newClusterFailure = "NEW_CLUSTER_FAIL"

// newClusterFailures lists failures to inject into the shared cluster run.
// fails lists the checks expected to fail. Every other check must pass.
var newClusterFailures = map[string]struct {
	broken   map[string]func(*newCluster)
	refuse   bool // the runner never has a server for the scale
	fails    []string
	says     string
	alsoSays []string
}{
	"no-server-for-the-scale": {
		refuse: true,
		fails:  []string{testmatrix.SharedTakenID, testmatrix.NewClusterKilledScale, testmatrix.NewClusterEmptyPool},
		says:   hardwareturn.ErrRefused.Error(),
	},
	// The platform never finishes the scale. What needs an active cluster can't
	// pass after that.
	"scale-left-updating": {
		broken: map[string]func(*newCluster){testmatrix.NewClusterKilledScale: func(n *newCluster) {
			n.editReads(func(row map[string]any) int {
				row["state"] = "updating"
				return http.StatusOK
			})
			n.t.Fatal("failed on purpose")
		}},
		fails: []string{testmatrix.NewClusterKilledScale, testmatrix.NewClusterEmptyPool, testmatrix.NewClusterDestroy},
		says:  "blocked: the cluster is still updating",
	},
	"scale-settles-late": {
		broken: map[string]func(*newCluster){testmatrix.NewClusterKilledScale: scaleSettlesLate},
		fails:  []string{testmatrix.NewClusterKilledScale, testmatrix.NewClusterEmptyPool},
		says:   "depends on " + testmatrix.NewClusterKilledScale,
	},
	"scale-settles-late-without-a-recovered-state": {
		broken: map[string]func(*newCluster){
			testmatrix.SharedRecovery:        func(n *newCluster) { n.t.Fatal("failed on purpose") },
			testmatrix.NewClusterKilledScale: scaleSettlesLate,
		},
		fails: []string{testmatrix.SharedRecovery, testmatrix.NewClusterKilledScale, testmatrix.NewClusterEmptyPool},
		says:  "depends on " + testmatrix.NewClusterKilledScale,
	},
	// The platform returns 409 when cleanup tries to delete a cluster whose
	// deletion is already in progress.
	"leftover-refuses-its-delete": {
		broken: map[string]func(*newCluster){testmatrix.NewClusterKilledScale: refuseLeftoverDelete(http.StatusConflict)},
		fails:  []string{testmatrix.NewClusterKilledScale, testmatrix.NewClusterEmptyPool, testmatrix.NewClusterDestroy},
		says:   "blocked: the cluster is still updating",
	},
	"cleanup-gets-a-504": {
		broken:   map[string]func(*newCluster){testmatrix.NewClusterKilledScale: refuseLeftoverDelete(http.StatusGatewayTimeout)},
		fails:    []string{testmatrix.NewClusterKilledScale, testmatrix.NewClusterEmptyPool, testmatrix.NewClusterDestroy},
		says:     "blocked: the cluster is still updating",
		alsoSays: []string{"answered HTTP 504"},
	},
	"leftover-stays": {
		broken: map[string]func(*newCluster){testmatrix.NewClusterKilledScale: refuseLeftoverDelete(http.StatusForbidden)},
		fails: []string{testmatrix.NewClusterKilledScale, testmatrix.NewClusterEmptyPool, testmatrix.NewClusterDestroy,
			testmatrix.NewClusterOwnDestroy, testmatrix.NewClusterLostCreate},
		says: "blocked: the cluster is still updating",
		alsoSays: []string{"cleanup didn't remove", "answered HTTP 403",
			"blocked, the shared cluster acc-pipeline-one-", "wasn't confirmed gone, so its server may still be in use"},
	},
	"short-cluster-stays": {
		broken: map[string]func(*newCluster){testmatrix.NewClusterOwnDestroy: func(n *newCluster) {
			p := n.short
			p.seed(p.token)
			p.recorder.interceptWrite(p.t, http.MethodDelete, p.path, http.StatusForbidden)
			p.t.Fatal("failed on purpose")
		}},
		fails: []string{testmatrix.NewClusterOwnDestroy, testmatrix.NewClusterLostCreate},
		says:  "failed on purpose",
		alsoSays: []string{"cleanup didn't remove acc-pipeline-own-",
			"blocked, the short cluster acc-pipeline-own-", "wasn't confirmed gone, so its server may still be in use"},
	},
	"recovery": {
		broken: map[string]func(*newCluster){testmatrix.SharedRecovery: func(n *newCluster) { n.t.Fatal("failed on purpose") }},
		fails:  []string{testmatrix.SharedRecovery},
		says:   "failed on purpose",
	},
	"tags-left-off": {
		broken: map[string]func(*newCluster){testmatrix.SharedTags: func(n *newCluster) {
			n.setTags(map[string]string{})
			n.t.Fatal("failed on purpose")
		}},
		fails: []string{testmatrix.SharedTags},
		says:  "failed on purpose",
	},
}

func scaleSettlesLate(n *newCluster) {
	until := time.Now().Add(3 * time.Second)
	n.editReads(func(row map[string]any) int {
		if time.Now().Before(until) {
			row["state"] = "updating"
		}
		return http.StatusOK
	})
	n.t.Fatal("failed on purpose")
}

func refuseLeftoverDelete(status int) func(*newCluster) {
	return func(n *newCluster) {
		n.editReads(func(row map[string]any) int {
			row["state"] = "updating"
			return http.StatusOK
		})
		n.recorder.interceptWrite(n.t, http.MethodDelete, n.path, status)
		n.t.Fatal("failed on purpose")
	}
}

func TestAccNewCluster_AFailedCheckHidesNoOther(t *testing.T) {
	fakeOnly(t, "it breaks a check on purpose")
	if os.Getenv("TF_ACC") == "" {
		skipTest(t, "TF_ACC is not set, so there is no fake to run against")
	}
	if name := os.Getenv(newClusterFailure); name != "" {
		runNewCluster(t, newClusterFailures[name].broken)
		return
	}
	t.Parallel()
	for name, failure := range newClusterFailures {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			env := []string{newClusterFailure + "=" + name, testmatrix.OtherCLIsEnv + "="}
			if failure.refuse {
				env = append(env, hardwareturn.DirEnv+"="+refuseGrowth(t))
			}
			out := runBrokenChild(t, "TestAccNewCluster_AFailedCheckHidesNoOther", env)
			var checks []string
			for _, check := range testmatrix.NewClusterChecks(nil) {
				checks = append(checks, strings.TrimPrefix(check, testmatrix.PipelineNewClusterTest+"/"))
			}
			requireOnlyFailures(t, out, "TestAccNewCluster_AFailedCheckHidesNoOther/", checks, failure.fails)
			for _, want := range append([]string{failure.says}, failure.alsoSays...) {
				if !strings.Contains(out, want) {
					t.Errorf("the output doesn't say %q", want)
				}
			}
			if t.Failed() {
				t.Log(out)
			}
		})
	}
}

// The first two answers are lost. If the platform refuses the requests that
// follow, the destroy gets another run.
func TestAccNewCluster_ARealRefusalGetsOneMoreDestroy(t *testing.T) {
	fakeOnly(t, "it answers for the platform")
	t.Parallel()
	// The transport sends once and retries a 503 six times.
	const unavailableAsks = 7
	for _, tc := range []struct {
		name    string
		status  int
		deletes bool          // the platform deletes the cluster all the same
		busy    time.Duration // the platform refuses for this long, and says so
	}{
		{"refused", http.StatusConflict, false, 0},
		{"refused with a time", http.StatusConflict, false, 4 * time.Second},
		{"late", http.StatusGatewayTimeout, true, 0},
		{"unavailable", http.StatusServiceUnavailable, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := newPipelineRun(t, "again")
			defer p.verifyBackend()
			uid := p.create()
			upstream, err := url.Parse(endpoint)
			if err != nil {
				t.Fatal(err)
			}
			proxy := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(upstream) }}
			var asked atomic.Int32
			var free atomic.Int64
			refusals := int32(1)
			if tc.status == http.StatusServiceUnavailable {
				refusals = unavailableAsks
			}
			platform := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodDelete || asked.Add(1) > refusals && time.Now().UnixNano() >= free.Load() {
					proxy.ServeHTTP(w, r)
					return
				}
				if tc.busy != 0 {
					free.CompareAndSwap(0, time.Now().Add(tc.busy).UnixNano())
					w.Header().Set("Retry-After", strconv.Itoa(int(tc.busy/time.Second)))
				}
				if tc.deletes {
					proxy.ServeHTTP(httptest.NewRecorder(), r)
				}
				pipelineRequest{status: tc.status}.answer(w)
			}))
			t.Cleanup(platform.Close)
			// The cleanup runs after these two servers are closed.
			direct := p.recorder
			defer func() { p.recorder = direct }()
			p.recorder = newPipelineRecorder(t, platform.URL)
			p.addEnv(provider.EnvVar("ENDPOINT"), p.recorder.endpoint)
			p.adopt()
			firstCode := p.destroyAfterLostAnswers(uid, unansweredDelete, unansweredDropped)
			if got := asked.Load(); got == 0 || tc.busy != 0 && got != 2 {
				t.Errorf("the platform saw %d deletes, want at least one, and only two if it named a time", got)
			}
			if got := asked.Load(); tc.status == http.StatusServiceUnavailable && (firstCode != 1 || got != unavailableAsks+1) {
				t.Errorf("the first destroy exited %d and the platform saw %d deletes, want exit 1 and %d deletes", firstCode, got, unavailableAsks+1)
			}
		})
	}
}

func TestNewCluster_DestroyRetryChecksPlanAndRequests(t *testing.T) {
	t.Parallel()
	const uid = "held-uid"
	address, path := clusterType+`.test["fixture"]`, goneFixturePath
	plan := &tfjson.Plan{ResourceChanges: []*tfjson.ResourceChange{{
		Mode:    tfjson.ManagedResourceMode,
		Address: address,
		Change: &tfjson.Change{
			Actions: tfjson.Actions{tfjson.ActionDelete},
			Before:  map[string]any{"uid": uid},
		},
	}}}
	// Each word is one request: a read by what it showed, or a delete by its status.
	trace := func(words ...string) destroyTrace {
		var d destroyTrace
		for i, word := range words {
			row := pipelineRequest{method: http.MethodGet, path: path, status: http.StatusOK}
			answer := clusterAnswer{row: i, path: path}
			switch word {
			case "204", "409", "504":
				row.method = http.MethodDelete
				status, err := strconv.Atoi(word)
				if err != nil {
					t.Fatal(err)
				}
				row.status = status
			case "cancel":
				row = pipelineRequest{method: http.MethodPost, path: path + "/cancel", status: http.StatusAccepted}
			case "404":
				row.status, answer.gone = http.StatusNotFound, true
			case "outage":
				row.status = http.StatusServiceUnavailable
			case "replacement":
				answer.uid, answer.state = "another-uid", "active"
			default:
				answer.uid, answer.state = uid, word
			}
			d.rows, d.answers = append(d.rows, row), append(d.answers, answer)
		}
		return d
	}
	for _, tc := range []struct {
		name      string
		plan      *tfjson.Plan
		planned   int // the first requests, which are the plan's
		trace     destroyTrace
		wantError string
	}{
		{"live and deleted", plan, 1, trace("active", "active", "204", "deleting", "404"), ""},
		{"refused once more, then deleted", plan, 1, trace("active", "active", "409", "active", "204", "404"), ""},
		{"no answer, but it took effect", plan, 1, trace("active", "active", "504", "deleting", "404"), ""},
		{"live for the plan, deleting for the apply", plan, 1, trace("active", "deleting", "404"), ""},
		{"live for the plan, gone for the apply", plan, 1, trace("active", "404"), ""},
		{"replaced since", plan, 1, trace("active", "replacement"), ""},
		{"gone for the plan", &tfjson.Plan{}, 1, trace("404"), ""},
		{"live reads only during refresh", &tfjson.Plan{}, 3, trace("active", "active", "404"), ""},
		{"gone on the second read", plan, 1, trace("active", "active", "404"), ""},
		{"deleting on the second read", plan, 1, trace("active", "active", "deleting", "404"), ""},
		{"gone after a refusal", plan, 1, trace("active", "active", "409", "active", "404"), ""},
		{"live without a delete", plan, 1, trace("active", "active", "active", "404"), "has no accepted delete"},
		{"live after a refusal", plan, 1, trace("active", "active", "409", "active", "active", "404"), "has no accepted delete"},
		{"live across an outage", plan, 1, trace("active", "active", "outage", "active", "404"), "has no accepted delete"},
		{"left while deleting", plan, 1, trace("active", "204", "deleting"), "before it saw the cluster gone"},
		{"only the plan saw it gone", plan, 1, trace("404"), "it got no answer"},
		{"an empty plan of a live cluster", &tfjson.Plan{}, 1, trace("active"), "before it saw the cluster gone"},
		{"two deletes", plan, 1, trace("active", "active", "204", "active", "204", "404"), "want at most one"},
		{"a delete from the plan", plan, 2, trace("active", "204", "404"), "want only deletes"},
		{"a cancel", plan, 1, trace("active", "active", "cancel", "404"), "want only deletes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := checkDestroyRetry(tc.plan, address, uid, path, tc.trace, tc.planned)
			if (err != nil) != (tc.wantError != "") || err != nil && !strings.Contains(err.Error(), tc.wantError) {
				t.Errorf("checking the second destroy returned %v, want %q", err, tc.wantError)
			}
		})
	}
}

func TestRefusalWaitHasItsOwnSetting(t *testing.T) {
	if got := refusalWait(t); got != 20*time.Second {
		t.Errorf("on the fake, a refused delete has %s, want 20 seconds", got)
	}
	t.Setenv(realConfirm, "fixture")
	if got := refusalWait(t); got != 2*time.Hour {
		t.Errorf("on a real API, a refused delete has %s, want two hours", got)
	}
	t.Setenv("ACC_REAL_PIPELINE_REFUSAL_WAIT", "3h")
	if got := refusalWait(t); got != 3*time.Hour {
		t.Errorf("a refused delete has %s, want the three hours that are set", got)
	}
}

func TestNewCluster_DestroyAfterLostAnswersChecksWrites(t *testing.T) {
	t.Parallel()
	path := goneFixturePath
	deletes := func(statuses ...int) []pipelineRequest {
		var rows []pipelineRequest
		for _, status := range statuses {
			rows = append(rows, pipelineRequest{method: http.MethodDelete, path: path, status: status})
		}
		return rows
	}
	lost := deletes(504, 0)
	for i := range lost {
		lost[i].fixture = true
	}
	for _, tc := range []struct {
		name      string
		writes    []pipelineRequest
		exit      int
		wantError string
	}{
		{"accepted", slices.Concat(lost, deletes(204)), 0, ""},
		{"refused", slices.Concat(lost, deletes(409)), 1, ""},
		{"late", slices.Concat(lost, deletes(504)), 1, ""},
		{"gone despite refusal", slices.Concat(lost, deletes(409)), 0, ""},
		{"unavailable", slices.Concat(lost, deletes(503)), 1, ""},
		{"deferred then accepted", slices.Concat(lost, deletes(429, 503, 204)), 0, ""},
		{"deferred then refused", slices.Concat(lost, deletes(503, 429, 409)), 1, ""},
		{"still unavailable", slices.Concat(lost, deletes(503, 503)), 1, ""},
		{"accepted but failed", slices.Concat(lost, deletes(503, 204)), 1, "although the platform accepted its delete"},
		{"two accepted", slices.Concat(lost, deletes(204, 204)), 0, "want 429 or 503 before the final delete"},
		{"refused then accepted", slices.Concat(lost, deletes(409, 204)), 0, "want 429 or 503 before the final delete"},
		{"ends with 429", slices.Concat(lost, deletes(503, 429)), 1, "want 204, 409, 504 or 503"},
		{"no platform request", lost, 1, "followed by platform deletes"},
		{"wrong lost answers", slices.Concat(deletes(504, 0), deletes(204)), 0, "followed by platform deletes"},
		{"wrong path", slices.Concat(lost, []pipelineRequest{{method: http.MethodDelete, path: path + "-other", status: 204}}), 0, "want a platform delete of"},
		{"unexpected write", slices.Concat(lost, []pipelineRequest{{method: http.MethodPatch, path: path, status: 503}}, deletes(204)), 0, "want a platform delete of"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := checkDestroyAfterLostAnswers(path, tc.writes, lost, tc.exit)
			if (err != nil) != (tc.wantError != "") || err != nil && !strings.Contains(err.Error(), tc.wantError) {
				t.Errorf("checking the destroy returned %v, want %q", err, tc.wantError)
			}
		})
	}
}

// refuseGrowth answers every request for servers in the returned directory with
// a refusal, as the runner does when the landscape has none.
func refuseGrowth(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	t.Cleanup(func() { stop(); <-done })
	go func() {
		defer close(done)
		desk := &hardwareturn.Desk{Dir: dir}
		for ctx.Err() == nil {
			request, err := desk.Next()
			if err == nil && request != nil && request.Peak {
				err = desk.Refuse(*request)
			}
			if err != nil {
				t.Error(err)
				return
			}
			select {
			case <-ctx.Done():
			case <-time.After(20 * time.Millisecond):
			}
		}
	}()
	return dir
}

// runBrokenChild runs a test that has to fail in a process of its own.
func runBrokenChild(t *testing.T, test string, env []string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+test+"$", "-test.v")
	cmd.Env = append(quietEnviron(), env...)
	out, err := cmd.CombinedOutput()
	var exited *exec.ExitError
	if !errors.As(err, &exited) || exited.ExitCode() != 1 {
		t.Fatalf("%s exited with %v, want 1\n%s", test, err, out)
	}
	return string(out)
}

func requireOnlyFailures(t *testing.T, out, parent string, checks, fails []string) {
	t.Helper()
	for _, check := range checks {
		verdict := "--- PASS: "
		if slices.Contains(fails, check) {
			verdict = "--- FAIL: "
		}
		if line := verdict + parent + check + " ("; !strings.Contains(out, line) {
			t.Errorf("the output has no %q", line)
		}
	}
}
