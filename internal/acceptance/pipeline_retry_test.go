package acceptance

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	tfjson "github.com/hashicorp/terraform-json"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

func TestPipelineRetryRequiresInPlaceWait(t *testing.T) {
	t.Parallel()
	raw := `{"format_version":"1.2","terraform_version":"1.5.0","prior_state":{"format_version":"1.2","values":{"root_module":{"resources":[{"mode":"managed","type":"k0rdent_kubernetes_cluster","values":{"state":"creating"}}]}}},"resource_changes":[{"mode":"managed","type":"k0rdent_kubernetes_cluster","change":{"actions":["update"],"after_unknown":{"state":true}}}]}`
	var plan tfjson.Plan
	if err := json.Unmarshal([]byte(raw), &plan); err != nil {
		t.Fatal(err)
	}
	p := &pipelineRun{cliRun: &cliRun{t: t}, recorder: &pipelineRecorder{}}
	if !p.retryWaitPlan("creating", &plan) {
		t.Fatal("a regenerated creating plan didn't enter the in-place wait path")
	}
	source, err := os.ReadFile("pipeline_retry_test.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"\t_, plan := p.plan(label, 0)\n\tstillCreating(plan)\n",
		"\n\tp.requireNoWrites(start, label+\" in-place wait\")\n",
	} {
		if !strings.Contains(string(source), want) {
			t.Errorf("creating retry lacks every-run evidence %q", want)
		}
	}
}

func TestPipelineSavedPlanRetryRegeneratesPlan(t *testing.T) {
	p, calls := savedPlanRetryStub(t)
	t.Setenv("PIPELINE_RETRY_CALLS", calls)
	out, code := p.applySavedPlanUnthrottled("retry", nil, func(plan *tfjson.Plan) {
		if p.retryWaitPlan("regenerated active plan", plan) {
			t.Error("the active regenerated plan was classified with stale creating state")
		}
	})
	if code != 0 {
		t.Fatalf("saved-plan retry exited %d: %s", code, out)
	}
	raw, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Fields(string(raw))
	if want := []string{"apply", "plan", "show", "apply"}; !slices.Equal(got, want) {
		t.Fatalf("saved-plan retry commands = %v, want %v", got, want)
	}
	t.Run("read window", testPipelineRetryReadWindow)
}

func testPipelineRetryReadWindow(t *testing.T) {
	t.Helper()
	p, calls := savedPlanRetryStub(t)
	t.Setenv("PIPELINE_RETRY_CALLS", calls)
	watch := &createWatch{hold: &creatingHold{}}
	var resumed atomic.Int32
	var replans int
	out, code, _, reads := p.applyWatchedRetry("retry", watch, true, func() { resumed.Add(1) }, func() {
		replans++
		watch.hold.edit(map[string]any{"state": "creating"})
		resp := &http.Response{Body: io.NopCloser(strings.NewReader(`{"uid":"cluster-uid","state":"creating"}`))}
		if err := watch.record(resp); err != nil {
			t.Fatal(err)
		}
	}, func(plan *tfjson.Plan) {
		p.retryWaitPlan("regenerated plan", plan)
		if len(watch.reads) != 0 || watch.hold.reads.Load() != 0 {
			t.Error("the regenerated plan's read counted toward an apply")
		}
	})
	if code != 0 || replans != 1 {
		t.Fatalf("saved-plan retry exited %d after %d replans: %s", code, replans, out)
	}
	if len(reads) != 0 || resumed.Load() != 0 {
		t.Fatalf("the stub apply had %v reads and %d kind resumes, want neither", reads, resumed.Load())
	}
}

func savedPlanRetryStub(t *testing.T) (*pipelineRun, string) {
	t.Helper()
	oldReal := realAPI
	oldDelay := tokenThrottleRetryDelay
	realAPI = true
	tokenThrottleRetryDelay = 0
	t.Cleanup(func() {
		realAPI = oldReal
		tokenThrottleRetryDelay = oldDelay
	})
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	stub := filepath.Join(dir, "terraform")
	body := `#!/bin/sh
printf '%s\n' "$1" >> "$PIPELINE_RETRY_CALLS"
case "$1" in
apply)
  if [ "$(grep -c '^apply$' "$PIPELINE_RETRY_CALLS")" = 1 ]; then
    printf '%s\n' "couldn't get an access token: 429 Too Many Requests"
    exit 1
  fi
  if ! grep -q '^plan$' "$PIPELINE_RETRY_CALLS"; then
    printf '%s\n' 'stale saved plan'
    exit 2
  fi
  ;;
show)
  if [ -n "$PIPELINE_RETRY_CHANGED" ] && [ "$(grep -c '^plan$' "$PIPELINE_RETRY_CALLS")" = 2 ]; then
    printf '%s\n' '{"format_version":"1.2","terraform_version":"1.5.0","resource_changes":[{"address":"k0rdent_kubernetes_cluster.test","mode":"managed","type":"k0rdent_kubernetes_cluster","change":{"actions":["delete"]}}]}'
    exit 0
  fi
  printf '%s\n' '{"format_version":"1.2","terraform_version":"1.5.0","prior_state":{"format_version":"1.2","values":{"root_module":{"resources":[{"address":"k0rdent_kubernetes_cluster.test","mode":"managed","type":"k0rdent_kubernetes_cluster","values":{"state":"active"}}]}}},"resource_changes":[{"address":"k0rdent_kubernetes_cluster.test","mode":"managed","type":"k0rdent_kubernetes_cluster","change":{"actions":["no-op"]}}]}'
  ;;
esac
`
	if err := os.WriteFile(stub, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	p := &pipelineRun{cliRun: &cliRun{t: t, terraform: stub, dir: dir}, token: "fixture-token"}
	return p, calls
}

func (p *pipelineRun) timedOutCreate() string {
	p.t.Helper()
	return p.timedOutCreateWithin(realOr("ACC_REAL_PIPELINE_SHORT_TIMEOUT", "1s"))
}

func (p *pipelineRun) timedOutCreateWithin(limit string) string {
	p.t.Helper()
	if !realAPI {
		p.addEnv("TF_VAR_display_name", createsSlowly)
	}
	p.addEnv("TF_VAR_create_timeout", limit)
	p.plan("timeout", 0)
	pipelineRequireWaitFailure(p.t, "timed-out create", p.applyExpect("timeout", 1))
	row := p.observe()
	uid := row.UID
	p.ownCreated(uid)
	p.checkState(uid, "creating")
	p.requireCreates(1)
	return uid
}

func pipelineRequireWaitFailure(t *testing.T, step, out string) {
	t.Helper()
	mustSay(t, step, out, "Resource postcondition failed", "is still being created", "The cluster isn't active.")
}

func pipelineRequireRetryWait(t *testing.T, label string, plan *tfjson.Plan) {
	t.Helper()
	actions := pipelineActions(plan)
	changes := pipelineManagedChanges(plan)
	valid := len(actions) == 1 && actions[0] == "update" && len(changes) == 1
	var afterUnknown any
	if len(changes) == 1 {
		afterUnknown = changes[0].Change.AfterUnknown
		unknown, ok := afterUnknown.(map[string]any)
		valid = valid && ok && unknown["state"] == true
	}
	if !valid {
		t.Fatalf("%s didn't plan an in-place wait with unknown state: actions = %v, after_unknown = %v",
			label, actions, afterUnknown)
	}
}

func pipelineRefreshedClusterState(t *testing.T, label string, plan *tfjson.Plan) string {
	t.Helper()
	if plan.PriorState == nil || plan.PriorState.Values == nil || plan.PriorState.Values.RootModule == nil {
		t.Fatalf("%s has no refreshed prior state", label)
	}
	var cluster *tfjson.StateResource
	for _, resource := range plan.PriorState.Values.RootModule.Resources {
		if resource.Mode != tfjson.ManagedResourceMode || resource.Type != clusterType {
			continue
		}
		if cluster != nil {
			t.Fatalf("%s refreshed more than one cluster resource", label)
		}
		cluster = resource
	}
	if cluster == nil {
		t.Fatalf("%s has no cluster in its refreshed prior state", label)
	}
	value, ok := cluster.AttributeValues["state"]
	if !ok {
		t.Fatalf("%s refreshed cluster has no state", label)
	}
	state, ok := value.(string)
	if !ok {
		t.Fatalf("%s refreshed cluster state = %v, want a string", label, value)
	}
	return state
}

func (p *pipelineRun) retryWaitPlan(label string, plan *tfjson.Plan) bool {
	p.t.Helper()
	switch state := pipelineRefreshedClusterState(p.t, label, plan); state {
	case "creating":
		pipelineRequireRetryWait(p.t, label, plan)
		return true
	case "active":
		p.requireActions(label, plan)
		return false
	default:
		p.t.Fatalf("%s refresh saw cluster state %q, want %q or %q", label, state, "creating", "active")
		return false
	}
}

func pipelineFinishRetry(t *testing.T, p *pipelineRun, uid string) {
	t.Helper()
	p.checkState(uid, "active")
	if got := p.observe().UID; got != uid {
		t.Fatalf("retry changed the platform UID from %s to %s", uid, got)
	}
	out, plan := p.plan("empty", 0, "-detailed-exitcode")
	p.requireActions("empty", plan)
	mustSay(t, "plan after recovery", out, "No changes.")
	p.requireCreates(1)
	p.adopt()
	p.destroy(uid)
	p.requireCreates(1)
}

// TestAccPipeline_RetryWhileCreating retries the same configuration and token.
// To pass, one apply must read creating at least twice, a poll interval apart, and
// active after that, at the wait's polling rate. A quicker change shows no wait.
// Each retry that times out must run for the full create timeout. Duration
// alone can't establish that the provider polled.
//
// A create that finishes between applies or before a second poll leaves too few
// reads to verify the wait. The test finishes that case and tries a fresh
// cluster, up to three clusters in all.
func TestAccPipeline_RetryWhileCreating(t *testing.T) { //nolint:paralleltest // the kind pause scales a shared worker, so this test must run alone
	kind := onLocalKind()
	if !kind {
		t.Parallel()
	}
	runPipelineCreatingRetries(t, kind, nil)
}

// retrySettleHook lets a test settle the create before a retry's plan or between
// that plan and its apply.
type retrySettleHook func(p *pipelineRun, hold *creatingHold, beforeApply bool)

func runPipelineCreatingRetries(t *testing.T, kind bool, hook retrySettleHook) {
	t.Helper()
	const clusters = 3
	for range clusters {
		if pipelineRetryCluster(t, kind, hook) {
			return
		}
	}
	t.Fatalf("none of the %d creates shows an apply that waited, because each settled between two applies or within one poll interval. The platform can do that, so this alone isn't a provider fault.", clusters)
}

// kindRetryTimeout is the create timeout that the first apply and a retry must
// run into while the kind worker is paused. With one account, the wait for a
// token can take a minute of it.
func kindRetryTimeout() time.Duration {
	if os.Getenv(kindProjectClients) != "" {
		return 20 * time.Second
	}
	return 2 * time.Minute
}

func pipelineRetryCluster(t *testing.T, kind bool, hook retrySettleHook) bool {
	t.Helper()
	p := newPipelineRun(t, "retry-creating")
	defer p.verifyBackend()
	name := provider.EnvVar("POLL_INTERVAL")
	value := os.Getenv(name)
	interval, err := time.ParseDuration(value)
	if err != nil || interval <= 0 {
		t.Fatalf("%s = %q, want a positive poll interval", name, value)
	}
	// The hardware case assumes creation will outlast the initial 20-minute
	// timeout.
	limit := 3 * time.Second
	var resumeWorker func()
	switch {
	case kind:
		limit, resumeWorker = kindRetryTimeout(), pauseKindWorkflowWorker(t)
	case realAPI:
		limit = 20 * time.Minute
	}
	watch := p.watchCreate()
	uid := p.timedOutCreateWithin(limit.String())
	config, vars := p.failedInputs()

	// settlesIn is the retry on which the test lets creation finish off hardware.
	const settlesIn = 2
	deadline := pipelineDeadline(t)
	var verdict retryVerdict
	for retry := 1; ; retry++ {
		verdict = p.retryCreating(fmt.Sprintf("retry-%d", retry), uid, watch, limit, interval, retry >= settlesIn, resumeWorker, hook)
		if verdict != retryStillCreating {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the create didn't settle within the retry window")
		}
	}
	if verdict != retryWaited && resumeWorker != nil {
		resumeWorker()
	}
	p.requireFailedInputs(config, vars)
	pipelineFinishRetry(t, p, uid)
	return verdict == retryWaited
}

// retryCreating plans and applies the same configuration once more, and judges
// that apply by what it read itself.
func (p *pipelineRun) retryCreating(label, uid string, watch *createWatch, limit, interval time.Duration, settle bool, resumeWorker func(), hook retrySettleHook) retryVerdict {
	t := p.t
	t.Helper()
	start := p.recorder.mark()
	creating := false
	stillCreating := func(plan *tfjson.Plan) {
		creating = p.retryWaitPlan(label, plan)
	}
	beforePlan := func() {
		if hook != nil {
			hook(p, watch.hold, false)
		}
	}
	beforePlan()
	_, plan := p.plan(label, 0)
	stillCreating(plan)
	if hook != nil {
		hook(p, watch.hold, true)
	}

	out, code, took, reads := p.applyWatchedRetry(label, watch, settle, resumeWorker, beforePlan, stillCreating)
	p.requireNoWrites(start, label+" in-place wait")
	t.Logf("terraform apply %s\n%s", label, out)
	p.requireNoManualRecovery("apply "+label, out)
	p.requireCreates(1)
	if code != 0 && code != 1 {
		t.Fatalf("terraform apply %s exited %d, want 0 or 1:\n%s", label, code, out)
	}
	if !creating {
		if code != 0 {
			t.Fatalf("terraform apply %s of the empty plan exited %d, want 0:\n%s", label, code, out)
		}
		return retrySettledBefore
	}
	verdict, err := judgeRetryApply(uid, code, took, limit, interval, reads)
	if err != nil {
		t.Fatalf("%s: %v", label, err)
	}
	t.Logf("%s: %s after %s and %d reads", label, verdict, took, len(reads))
	if verdict == retryStillCreating {
		pipelineRequireWaitFailure(t, "timed-out "+label, out)
		p.checkState(uid, "creating")
		if got := p.observe().UID; got != uid {
			t.Fatalf("timed-out %s changed the platform UID from %s to %s", label, uid, got)
		}
	}
	return verdict
}

// applyWatchedRetry returns the time and the reads of the last apply only. A
// throttled apply gets a new plan first, and that plan's reads don't count.
func (p *pipelineRun) applyWatchedRetry(label string, watch *createWatch, settle bool, resumeWorker, beforePlan func(), checkPlan func(*tfjson.Plan)) (string, int, time.Duration, []createRead) {
	p.t.Helper()
	finish := watch.startApply(settle, resumeWorker)
	start := time.Now()
	out, code := p.applySavedPlanUnthrottled(label, func() {
		finish()
		beforePlan()
	}, func(plan *tfjson.Plan) {
		checkPlan(plan)
		finish = watch.startApply(settle, resumeWorker)
		start = time.Now()
	})
	took := time.Since(start)
	return out, code, took, finish()
}

// createRead is one answer to a read of the cluster.
type createRead struct {
	UID   string    `json:"uid"`
	State string    `json:"state"`
	at    time.Time // when the answer went to the provider
}

// createWatch records what each apply read.
type createWatch struct {
	hold     *creatingHold
	mu       sync.Mutex
	applying bool
	reads    []createRead
	first    chan struct{} // closed at the first read of an apply
}

func (p *pipelineRun) watchCreate() *createWatch {
	w := &createWatch{hold: &creatingHold{}}
	p.recorder.setResponseEdit(func(resp *http.Response) error {
		if !pipelineResponseIs(resp, http.MethodGet, p.path, http.StatusOK) {
			return nil
		}
		if !realAPI {
			if err := editClusterRead(resp, p.path, w.hold.edit); err != nil {
				return err
			}
		}
		return w.record(resp)
	})
	return w
}

// record leaves the answer as it came, compressed or not.
func (w *createWatch) record(resp *http.Response) error {
	body, err := readPipelineResponseBody(resp)
	if err != nil {
		return err
	}
	var read createRead
	if err := json.NewDecoder(bytes.NewReader(body)).Decode(&read); err != nil {
		return err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.applying {
		return nil
	}
	read.at = time.Now()
	w.reads = append(w.reads, read)
	if w.first != nil {
		close(w.first)
		w.first = nil
	}
	return nil
}

// startApply returns a function that ends the apply and returns what it read.
// With settle, the fake releases after enough reads and kind resumes at the
// apply's first read.
func (w *createWatch) startApply(settle bool, resumeWorker func()) func() []createRead {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.applying = true
	w.hold.applying.Store(settle)
	var resumed, stop chan struct{}
	if settle && resumeWorker != nil {
		first := make(chan struct{})
		w.first, resumed, stop = first, make(chan struct{}), make(chan struct{})
		go func() {
			defer close(resumed)
			select {
			case <-first:
				resumeWorker()
			case <-stop:
			}
		}()
	}
	return func() []createRead {
		w.mu.Lock()
		w.hold.applying.Store(false)
		w.applying = false
		reads := w.reads
		w.reads = nil
		if w.first != nil {
			close(stop)
			w.first = nil
		}
		w.mu.Unlock()
		if resumed != nil {
			<-resumed
		}
		return reads
	}
}

// creatingHold keeps the fake's cluster in creating until the applies under test
// have read it that way often enough. The fake settles a create within a second.
// A real API answers for itself.
type creatingHold struct {
	applying, released atomic.Bool
	reads              atomic.Int32
}

// heldApplyReads is more than an apply reads before its wait begins.
const heldApplyReads = 25

func (p *pipelineRun) holdCreating() *creatingHold {
	h := &creatingHold{}
	if !realAPI {
		p.editReads(h.edit)
	}
	return h
}

func (h *creatingHold) edit(row map[string]any) int {
	if h.applying.Load() && h.reads.Add(1) > heldApplyReads {
		h.released.Store(true)
	}
	if !h.released.Load() {
		row["state"] = "creating"
	}
	return http.StatusOK
}

func (h *creatingHold) startApply() { h.applying.Store(true) }

func (h *creatingHold) requireReleased(t *testing.T) {
	t.Helper()
	if !realAPI && !h.released.Load() {
		t.Fatalf("the apply read the cluster %d times, so it never saw it leave creating", h.reads.Load())
	}
}
