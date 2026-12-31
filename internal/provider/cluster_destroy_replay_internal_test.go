package provider

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/fakeserver"
)

// destroyPoint is one state of formal/ClusterDestroy.tla, as
// formal/generate_test.go writes it, with the action that reached it.
type destroyPoint struct {
	Action, Phase, Policy string
	Tracked               bool
	Remote                struct {
		State                  string
		UID, Admissions, Fails int
	}
}

type destroyCase struct {
	Model, Name string
	Trace       []destroyPoint
}

// destroyStage is one apply of a generated trace: the DELETE outcomes it
// scripts, the platform steps to take before given provider requests, and
// the state it ends in.
type destroyStage struct {
	deletes      []string
	env          []destroyEnv
	interruptAt  string
	stopAfter    int
	cancels      int
	commitLost   bool
	end          destroyPoint
	remoteAt     destroyPoint
	failedStop   bool
	afterwards   []destroyEnv
	interruption bool
}

// destroyEnv is a platform step the model takes while the provider is in
// phase, so the proxy takes it before the request that leaves phase.
type destroyEnv struct {
	phase         string
	after         int
	before, point destroyPoint
}

var destroyClientSteps = map[string]bool{
	"ReadBeforeDelete": true, "DispatchDelete": true, "AnswerDelete": true, "LoseDeleteAnswer": true,
	"ConfirmDelete": true, "RequestCancel": true, "WaitBusy": true, "WaitDelete": true,
	"CommitAbsent": true, "TeardownFailedStop": true,
}

// destroyStages splits a trace at each Reapply and projects its steps onto
// provider HTTP calls.
func (c destroyCase) destroyStages(t *testing.T) []destroyStage {
	t.Helper()
	stages := []destroyStage{{}}
	for i, point := range c.Trace[1:] {
		before := c.Trace[i]
		stage := &stages[len(stages)-1]
		if point.Action == "Reapply" {
			stages = append(stages, destroyStage{})
			continue
		}
		later := len(stage.afterwards)
		if !stage.project(before, point) {
			t.Fatalf("no protocol projection for %s", point.Action)
		}
		if len(stage.afterwards) == later {
			stage.end = point
		}
		if len(stage.afterwards) == 0 {
			stage.remoteAt = point
		}
	}
	return stages
}

func (s *destroyStage) project(before, point destroyPoint) bool {
	switch {
	case point.Action == "Interrupt":
		s.interrupt(before)
	case point.Action == "RequestCancel":
		s.cancels++
	case point.Action == "TeardownFailedStop":
		s.failedStop = true
	case point.Action == "AnswerDelete":
		s.deletes = append(s.deletes, "answer")
	case point.Action == "LoseDeleteAnswer" && point.Remote.Admissions > before.Remote.Admissions:
		s.deletes = append(s.deletes, "lose-admitted")
	case point.Action == "LoseDeleteAnswer":
		s.deletes = append(s.deletes, "lose-refused")
	case destroyClientSteps[point.Action]:
	case s.interruption || before.Phase == "stopped" || before.Phase == "commit" || before.Phase == "done":
		s.afterwards = append(s.afterwards, destroyEnv{phase: before.Phase, before: before, point: point})
	case slices.Contains([]string{"DeliverLate", "FinishPriorOperation", "FinishTeardown", "FailTeardown", "ForeignCreate"}, point.Action):
		s.env = append(s.env, destroyEnv{phase: before.Phase, after: len(s.deletes), before: before, point: point})
	default:
		return false
	}
	return true
}

func (s *destroyStage) interrupt(before destroyPoint) {
	s.interruption = true
	s.stopAfter = len(s.deletes)
	switch before.Phase {
	case "wire":
		s.deletes = append(s.deletes, "hold")
	case "commit":
		s.commitLost = true
	default:
		s.interruptAt = before.Phase
	}
}

func TestClusterDestroyModelReplay(t *testing.T) {
	path := os.Getenv("FORMAL_LIFECYCLE_JSON")
	if path == "" {
		t.Skip("set FORMAL_TLA_JAR and run go test ./formal, which replays these")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var input struct {
		Seed  int
		Cases []destroyCase
	}
	if err = json.Unmarshal(data, &input); err != nil {
		t.Fatalf("read lifecycle replay: %v", err)
	}
	// A delete whose answer is lost goes out again while the lost ones stay under
	// maxDeleteAsks, as ClusterDestroy has it, and after that for as long as the
	// outage limit lasts. The model has no clock, so the limit is as short as it goes.
	limit := destroyOutageLimit
	destroyOutageLimit = time.Nanosecond
	t.Cleanup(func() { destroyOutageLimit = limit })
	fake := startLifecycleFake(t)
	ran := 0
	for _, c := range input.Cases {
		if c.Model != "destroy" || (os.Getenv("FORMAL_DESTROY_CASE") != "" && os.Getenv("FORMAL_DESTROY_CASE") != c.Name) {
			continue
		}
		ran++
		t.Run(c.Name, func(t *testing.T) {
			t.Logf("seed %d, %s: %s", input.Seed, c.Name, destroyActions(c.Trace))
			r := newDestroyReplay(t, fake, c)
			r.run(t)
		})
	}
	if ran == 0 {
		t.Fatal("no destroy cases in the replay input")
	}
}

func destroyActions(trace []destroyPoint) string {
	var actions []string
	for _, p := range trace {
		actions = append(actions, p.Action)
	}
	return strings.Join(actions, " ")
}

// destroyReplay drives one generated case: it seeds the cluster, runs each
// stage's apply through a scripted proxy, and checks each stage's end.
type destroyReplay struct {
	c       destroyCase
	id      string
	sender  *formalProxy
	newRun  func(token string) *protocolRun
	null    tftypes.Value
	current applied

	mu          sync.Mutex
	auth        string
	ours        string
	theirs      string
	occupant    string
	held        []formalRequest
	admissions  map[string]int
	seedStop    bool
	posted      bool
	stage       *destroyStage
	interrupt   context.CancelFunc
	deleteIndex int
	pending     []destroyEnv
	lastWrite   string
	gets        int
	interrupted bool
	err         error
	calls       []string
	cancels     int
	losses      int
}

func newDestroyReplay(t *testing.T, fake *fakeserver.Fake, c destroyCase) *destroyReplay {
	t.Helper()
	id := replayID("fd", c.Name)
	r := &destroyReplay{c: c, id: id, admissions: map[string]int{}}
	r.sender = &formalProxy{fake: fake, path: formalCollection + "/" + id}
	display := "fake-deletes-slowly"
	if slices.ContainsFunc(c.Trace, func(p destroyPoint) bool { return p.Action == "FailTeardown" }) {
		display += " fake-teardown-fails"
	}
	if c.Trace[0].Remote.State == "busy" {
		display += " fake-creates-slowly"
	}
	proxy := httptest.NewServer(r)
	t.Cleanup(proxy.Close)
	r.newRun = destroyClusterRun(t, proxy.URL, id, fake, display, c.Trace[0].Policy)
	return r
}

func (r *destroyReplay) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	body, err := readRequestBody(req)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	call := formalRequest{req.Method, req.URL.RequestURI(), req.Header.Clone(), body}
	r.mu.Lock()
	defer r.mu.Unlock()
	if auth := req.Header.Get("Authorization"); auth != "" && strings.HasPrefix(req.URL.Path, "/v1/regions/") {
		r.auth = auth
	}
	onCluster := req.URL.Path == r.sender.path || req.URL.Path == r.sender.path+"/cancel"
	if r.seedStop && r.posted && onCluster && req.Method == http.MethodGet {
		r.interrupt()
		dropConnection(w, &r.err)
		return
	}
	if r.stage == nil && req.Method == http.MethodPost && req.URL.Path == formalCollection {
		r.posted = true
	}
	if r.stage == nil || !onCluster {
		r.relay(req.Context(), w, call)
		return
	}
	r.scripted(req.Context(), w, call)
}

// scripted serves one provider call on the cluster while a stage runs.
func (r *destroyReplay) scripted(ctx context.Context, w http.ResponseWriter, call formalRequest) {
	phases := r.phasesOf(call)
	if err := r.runPending(ctx, phases); err != nil {
		r.fail(w, err)
		return
	}
	r.calls = append(r.calls, fmt.Sprintf("%s %v after %d", call.method, phases, r.deleteIndex))
	if !r.interrupted && r.deleteIndex == r.stage.stopAfter && slices.Contains(r.interruptPhasesOf(call, phases), r.stage.interruptAt) {
		r.interrupted = true
		r.interrupt()
		dropConnection(w, &r.err)
		return
	}
	switch call.method {
	case http.MethodDelete:
		r.deleteCall(ctx, w, call)
	case http.MethodPost:
		r.lastWrite, r.gets = "cancel", 0
		r.cancels++
		r.relay(ctx, w, call)
	default:
		r.gets++
		r.relay(ctx, w, call)
	}
}

// phasesOf names the model phases a provider call leaves: the platform steps
// the model takes in those phases happen before it. Every write follows the
// ownership gate's read (ownership_gate.go#managedWrite). After a refused
// DELETE and its confirming read, a GET before the model's cancel is that
// gate read: the provider is still in the cancel phase, not waiting.
func (r *destroyReplay) phasesOf(call formalRequest) []string {
	switch {
	case call.method == http.MethodDelete:
		return []string{"preread", "send", "wire", "wait-busy"}
	case call.method == http.MethodPost:
		return []string{"cancel"}
	case r.lastWrite == "" && r.gets == 0:
		return []string{"preread"}
	case r.lastWrite == "":
		return []string{"wait-delete"}
	case (r.lastWrite == "lost" || r.lastWrite == "refused") && r.gets == 0:
		return []string{"confirm", "confirm-lost"}
	case r.lastWrite == "refused" && r.cancels < r.stage.cancels:
		return []string{"cancel"}
	case r.lastWrite == "lost" || r.lastWrite == "admitted":
		return []string{"wait-delete"}
	default:
		return []string{"wait-busy"}
	}
}

// interruptPhasesOf names the phases an interruption stops the provider in
// at this call. A DELETE leaves preread and send: a stop in wait-busy comes
// at a poll, before the provider has seen the operation finish.
func (r *destroyReplay) interruptPhasesOf(call formalRequest, phases []string) []string {
	if call.method == http.MethodDelete {
		return []string{"preread", "send"}
	}
	return phases
}

func (r *destroyReplay) runPending(ctx context.Context, phases []string) error {
	for len(r.pending) > 0 && r.pending[0].after == r.deleteIndex && slices.Contains(phases, r.pending[0].phase) {
		if err := r.platform(ctx, r.pending[0]); err != nil {
			return fmt.Errorf("%s in %s: %w", r.pending[0].point.Action, r.pending[0].phase, err)
		}
		r.pending = r.pending[1:]
	}
	return nil
}

func (r *destroyReplay) deleteCall(ctx context.Context, w http.ResponseWriter, call formalRequest) {
	if r.deleteIndex >= len(r.stage.deletes) {
		r.fail(w, fmt.Errorf("provider sent DELETE %d, the model sends %d", r.deleteIndex+1, len(r.stage.deletes)))
		return
	}
	if r.gets == 0 && r.lastWrite != "" {
		r.fail(w, fmt.Errorf("provider sent DELETE %d with no read since its last write", r.deleteIndex+1))
		return
	}
	outcome := r.stage.deletes[r.deleteIndex]
	r.deleteIndex++
	r.gets = 0
	switch outcome {
	case "hold":
		r.held = append(r.held, call)
		r.interrupted = true
		r.interrupt()
		dropConnection(w, &r.err)
		return
	case "lose-refused":
		r.lastWrite = "lost"
		r.loseAnswer(w)
		return
	}
	reply, err := r.forwardDelete(ctx, call)
	if err != nil {
		r.fail(w, err)
		return
	}
	if outcome == "lose-admitted" {
		if reply.status >= 300 {
			r.fail(w, fmt.Errorf("the model admits a DELETE whose answer is lost, and the fake answered %d", reply.status))
			return
		}
		r.lastWrite = "lost"
		r.loseAnswer(w)
		return
	}
	r.lastWrite = "refused"
	if reply.status < 300 {
		r.lastWrite = "admitted"
	}
	r.err = errors.Join(r.err, writeReply(w, reply))
}

// forwardDelete sends a DELETE to the fake and counts it against the cluster
// under the ID when the fake admits it.
func (r *destroyReplay) forwardDelete(ctx context.Context, call formalRequest) (formalReply, error) {
	reply, err := r.sender.send(ctx, call)
	if err == nil && reply.status < 300 {
		r.admissions[r.occupant]++
	}
	return reply, err
}

func (r *destroyReplay) relay(ctx context.Context, w http.ResponseWriter, call formalRequest) {
	reply, err := r.sender.send(ctx, call)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	r.err = errors.Join(r.err, writeReply(w, reply))
}

// loseAnswer loses a DELETE's answer three ways in turn: a 504, a 502 and a
// dropped connection, the replies the provider can't tell from no answer.
func (r *destroyReplay) loseAnswer(w http.ResponseWriter) {
	r.losses++
	switch r.losses % 3 {
	case 1:
		w.WriteHeader(http.StatusGatewayTimeout)
	case 2:
		w.WriteHeader(http.StatusBadGateway)
	default:
		dropConnection(w, &r.err)
		return
	}
}

func writeReply(w http.ResponseWriter, reply formalReply) error {
	for header, values := range reply.header {
		w.Header()[header] = values
	}
	w.WriteHeader(reply.status)
	_, err := w.Write(reply.body)
	return err
}

func (r *destroyReplay) fail(w http.ResponseWriter, err error) {
	if r.err == nil {
		r.err = err
	}
	http.Error(w, err.Error(), http.StatusInternalServerError)
}

// platform takes one model environment step on the fake. A late DELETE the
// model doesn't admit expires unanswered.
func (r *destroyReplay) platform(ctx context.Context, step destroyEnv) error {
	point := step.point
	switch point.Action {
	case "DeliverLate":
		if len(r.held) == 0 {
			return fmt.Errorf("the model delivers a DELETE the proxy never held")
		}
		call := r.held[0]
		r.held = r.held[1:]
		if point.Remote.Admissions == step.before.Remote.Admissions && slices.Contains([]string{"active", "failed"}, step.before.Remote.State) {
			return nil
		}
		reply, err := r.forwardDelete(ctx, call)
		if err == nil && (reply.status < 300) != (point.Remote.Admissions > step.before.Remote.Admissions) {
			err = fmt.Errorf("late DELETE answered %d, model remote %+v", reply.status, point.Remote)
		}
		return err
	case "FinishTeardown":
		r.occupant = ""
		return r.awaitRemote(ctx, "absent")
	case "ForeignCreate":
		return r.foreignCreate(ctx)
	default:
		return r.awaitRemote(ctx, point.Remote.State)
	}
}

// awaitRemote reads the cluster until the fake shows the model's state. Each
// read advances the fake as a provider read would.
func (r *destroyReplay) awaitRemote(ctx context.Context, want string) error {
	var last string
	for range 100 {
		row, err := r.sender.inspect(ctx)
		if err != nil {
			return err
		}
		if last = destroyLifecycle(row); last == want {
			return nil
		}
	}
	return fmt.Errorf("the fake stayed %q, the model wants %q", last, want)
}

func destroyLifecycle(row formalRow) string {
	switch {
	case row.UID == "":
		return "absent"
	case row.Operation.Status == "cancelling":
		return "cancelling"
	case row.State == "creating" || row.State == "updating":
		return "busy"
	}
	return row.State
}

// foreignCreate has another tool create its own cluster under the freed ID.
func (r *destroyReplay) foreignCreate(ctx context.Context) error {
	body, err := json.Marshal(map[string]any{
		"id": r.id, "clusterType": "/v1/regions/" + formalRegion + "/compute/cluster-types/gpu-training",
		"displayName": "another tool", "tags": map[string]string{createTokenTag(): formalForeign},
	})
	if err != nil {
		return err
	}
	header := http.Header{"Authorization": {r.auth}, "Content-Type": {"application/json"}}
	reply, err := r.sender.send(ctx, formalRequest{http.MethodPost, formalCollection, header, body})
	if err != nil || reply.status != http.StatusCreated {
		return fmt.Errorf("another tool's create answered %d: %v %s", reply.status, err, reply.body)
	}
	row, err := reply.row()
	if err != nil {
		return err
	}
	r.theirs, r.occupant = row.UID, row.UID
	return r.awaitRemote(ctx, "active")
}

// replayID names a case's object under a 63-character limit. Case names run
// longer and share prefixes, so a hash of the whole name keeps them apart.
func replayID(prefix, name string) string {
	sum := sha256.Sum256([]byte(name))
	short := strings.TrimRight(name[:min(len(name), 40)], "-")
	return fmt.Sprintf("%s-%s-%x", prefix, short, sum[:4])
}

func destroyClusterRun(t *testing.T, endpoint, id string, fake *fakeserver.Fake, display, policy string) func(string) *protocolRun {
	t.Helper()
	return func(token string) *protocolRun {
		values := map[string]tftypes.Value{
			"id": str(id), "project": str(formalProject), "region": str(formalRegion),
			"cluster_type": str("/v1/regions/" + formalRegion + "/compute/cluster-types/gpu-training"),
			"display_name": str(display), createTokenAttribute: str(token), onCreateTimeoutAttribute: str(createTimeoutKeeps),
			onDestroyBusyAttribute: str(policy),
		}
		provider := &aiProvider{version: "test", lookupEnv: envMap(saEnv(map[string]string{
			EnvVar(envClientID): fake.Secrets["FAKE_CLIENT_ID"], EnvVar(envClientSecret): fake.Secrets["FAKE_CLIENT_SECRET"],
		}))}
		return newProtocolRunWithProvider(t, endpoint, clusterResourceSuffix, values, nil, provider)
	}
}

func (r *destroyReplay) run(t *testing.T) {
	t.Helper()
	r.seed(t)
	for index, stage := range r.c.destroyStages(t) {
		r.runStage(t, &stage)
		if err := r.checkStage(t, stage); err != nil {
			t.Fatalf("apply %d: %v\ncalls: %s\ndiagnostics: %s", index+1, err, strings.Join(r.calls, "; "), protoDiagText(r.current.diags))
		}
		for _, step := range stage.afterwards {
			if err := r.platform(t.Context(), step); err != nil {
				t.Fatalf("after apply %d, %s: %v", index+1, step.point.Action, err)
			}
		}
	}
	r.checkConverged(t)
}

// seed makes the cluster the trace starts from: ours active, ours still
// creating, or another tool's under the ID after ours was deleted.
func (r *destroyReplay) seed(t *testing.T) {
	t.Helper()
	run := r.newRun(formalToken)
	r.null = tftypes.NewValue(run.obj, nil)
	busy := r.c.Trace[0].Remote.State == "busy"
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r.mu.Lock()
	r.seedStop, r.interrupt = busy, cancel
	r.mu.Unlock()
	created := run.apply(ctx, r.null, run.plan(r.null, nil))
	r.mu.Lock()
	r.seedStop, r.interrupt = false, nil
	r.mu.Unlock()
	if created.state.IsNull() || (!busy && len(diagnosticErrors(created.diags)) != 0) {
		t.Fatalf("seed cluster, busy %v: %s", busy, protoDiagText(created.diags))
	}
	r.current = applied{state: created.state, private: created.private}
	row, err := r.sender.inspect(t.Context())
	if err != nil || row.UID == "" || (destroyLifecycle(row) == "busy") != busy {
		t.Fatalf("read seeded cluster %+v, busy %v: %v", row, busy, err)
	}
	r.ours, r.occupant = row.UID, row.UID
	if r.c.Trace[0].Remote.UID == 2 {
		r.replaceOurs(t)
	}
}

func (r *destroyReplay) replaceOurs(t *testing.T) {
	t.Helper()
	header := http.Header{"Authorization": {r.auth}}
	reply, err := r.sender.send(t.Context(), formalRequest{http.MethodDelete, r.sender.path, header, nil})
	if err != nil || reply.status >= 300 {
		t.Fatalf("delete ours out of band: %d %v", reply.status, err)
	}
	if err = r.awaitRemote(t.Context(), "absent"); err != nil {
		t.Fatal(err)
	}
	r.occupant = ""
	if err = r.foreignCreate(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func (r *destroyReplay) runStage(t *testing.T, stage *destroyStage) {
	t.Helper()
	run := r.newRun(formalToken)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r.mu.Lock()
	r.stage, r.interrupt, r.deleteIndex, r.pending = stage, cancel, 0, slices.Clone(stage.env)
	r.lastWrite, r.gets, r.interrupted, r.err, r.calls, r.cancels = "", 0, false, nil, nil, 0
	r.mu.Unlock()
	prior := r.current
	result := run.apply(ctx, prior.state, protoPlan{state: r.null, private: prior.private})
	r.mu.Lock()
	r.stage, r.interrupt = nil, nil
	r.mu.Unlock()
	switch {
	case stage.commitLost:
		r.current = applied{state: prior.state, private: prior.private, diags: result.diags}
	case result.private == nil:
		r.current = applied{state: result.state, private: prior.private, diags: result.diags}
	default:
		r.current = result
	}
}

// checkStage compares the end of one apply with the model's end of it.
func (r *destroyReplay) checkStage(t *testing.T, stage destroyStage) error {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case r.err != nil:
		return r.err
	case r.deleteIndex != len(stage.deletes):
		return fmt.Errorf("provider sent %d DELETEs, the model sends %d", r.deleteIndex, len(stage.deletes))
	case len(r.pending) != 0:
		return fmt.Errorf("provider never reached the model's %s in %s", r.pending[0].point.Action, r.pending[0].phase)
	case stage.interruptAt != "" && !r.interrupted:
		return fmt.Errorf("provider never reached the interruption in %s", stage.interruptAt)
	case r.cancels != stage.cancels:
		return fmt.Errorf("provider sent %d cancels, the model %d", r.cancels, stage.cancels)
	}
	if err := r.checkOutcome(stage); err != nil {
		return err
	}
	return r.checkRemote(t.Context(), stage.remoteAt)
}

func (r *destroyReplay) checkOutcome(stage destroyStage) error {
	errs := diagnosticErrors(r.current.diags)
	stopped := stage.failedStop || (stage.end.Phase == "stopped" && !stage.commitLost)
	switch {
	case stopped && len(errs) == 0:
		return fmt.Errorf("the model stopped this apply, and the provider ended it without an error")
	case !stopped && len(errs) != 0:
		return fmt.Errorf("the model ends %s, and the provider failed: %v", stage.end.Phase, errs)
	case r.current.state.IsNull() == stage.end.Tracked:
		return fmt.Errorf("state is null %v, the model tracks %v", r.current.state.IsNull(), stage.end.Tracked)
	}
	return nil
}

// checkRemote compares the fake with the model: who holds the ID, how many
// DELETEs that cluster admitted, and its state where the model settles one.
func (r *destroyReplay) checkRemote(ctx context.Context, end destroyPoint) error {
	want := map[int]string{0: "", 1: r.ours, 2: r.theirs}[end.Remote.UID]
	if r.occupant != want {
		return fmt.Errorf("the ID holds %q, the model has UID %d (%q)", r.occupant, end.Remote.UID, want)
	}
	if want != "" && r.admissions[want] != end.Remote.Admissions {
		return fmt.Errorf("NoDoubleDelete/NoForeignDelete: %q admitted %d DELETEs, the model %d", want, r.admissions[want], end.Remote.Admissions)
	}
	if !slices.Contains([]string{"absent", "active", "failed", "deleting"}, end.Remote.State) {
		return nil
	}
	row, err := r.sender.inspect(ctx)
	if err != nil {
		return err
	}
	if got := destroyLifecycle(row); got != end.Remote.State || row.UID != want {
		return fmt.Errorf("the fake holds %q %s, the model %q %s", row.UID, got, want, end.Remote.State)
	}
	return nil
}

// checkConverged holds the case to NextApplyConverges: nothing tracked, our
// cluster gone, another tool's untouched, and each DELETE beyond the first
// on ours after a failed teardown.
func (r *destroyReplay) checkConverged(t *testing.T) {
	t.Helper()
	last := r.c.Trace[len(r.c.Trace)-1]
	if last.Phase != "done" || last.Tracked || !r.current.state.IsNull() {
		t.Fatalf("the trace ends %s tracked %v, state null %v", last.Phase, last.Tracked, r.current.state.IsNull())
	}
	fails := 0
	for _, p := range r.c.Trace {
		if p.Remote.UID == 1 {
			fails = max(fails, p.Remote.Fails)
		}
	}
	if r.admissions[r.ours] > fails+1 || (r.theirs != "" && r.admissions[r.theirs] != 0) {
		t.Fatalf("ours admitted %d DELETEs after %d failed teardowns, theirs %d", r.admissions[r.ours], fails, r.admissions[r.theirs])
	}
	row, err := r.sender.inspect(t.Context())
	if err != nil || (row.UID != "" && row.UID != r.theirs) {
		t.Fatalf("after the last apply the ID holds %q, ours was %q: %v", row.UID, r.ours, err)
	}
}

const formalProjectPath = "/v1/regions/" + formalRegion + "/projects/" + formalProject

// destroyReplayKind is a kind the shared destroy deletes, made on the fake
// through the provider as an apply would make it, after its parents.
type destroyReplayKind struct {
	name, suffix, collection, id string
	config                       map[string]tftypes.Value
	nested                       map[string]map[string]string
	parents                      []destroyReplayKind
	groups                       []string
	global                       bool // not in a project, as a project itself isn't
}

func formalNetwork(id string) destroyReplayKind {
	return destroyReplayKind{name: "network", suffix: networkResourceSuffix, id: id,
		collection: formalProjectPath + "/networking/networks",
		nested:     map[string]map[string]string{"evpn": {"service_type": "l3vpn"}}}
}

func destroyReplayKinds() []destroyReplayKind {
	return []destroyReplayKind{
		formalNetwork("formal-network-swap"),
		{name: "subnet", suffix: subnetResourceSuffix, id: "formal-subnet-swap",
			collection: formalProjectPath + "/networking/networks/formal-subnet-parent/subnets",
			config: map[string]tftypes.Value{"network": str("formal-subnet-parent"),
				"address_pool":  str("/v1/regions/" + formalRegion + "/networking/address-pools/tenant"),
				"prefix_length": tftypes.NewValue(tftypes.Number, 24)},
			parents: []destroyReplayKind{formalNetwork("formal-subnet-parent")}},
		{name: "security group", suffix: securityGroupResourceSuffix, id: "formal-security-group-swap",
			collection: formalProjectPath + "/networking/security-groups"},
		{name: "file store", suffix: fileStoreResourceSuffix, id: "formal-file-store-swap",
			collection: formalProjectPath + "/storage/file-stores",
			config:     map[string]tftypes.Value{"share_type": str("general"), "capacity_gib": tftypes.NewValue(tftypes.Number, 1024)}},
		{name: "project", suffix: projectResourceSuffix, id: "formal-project-swap", global: true,
			collection: "/v1/regions/global/organizations/org-demo/projects",
			config:     map[string]tftypes.Value{"organization_id": str("org-demo")}},
		{name: "VPC peering", suffix: vpcPeeringResourceSuffix, id: "formal-peering-swap",
			collection: formalProjectPath + "/networking/vpcs/vpc-formal-peer-local/peerings",
			config: map[string]tftypes.Value{"vpc": str("vpc-formal-peer-local"),
				"remote_vpc": str(formalProjectPath + "/networking/vpcs/vpc-formal-peer-remote")},
			groups: []string{"formal-peer-local", "formal-peer-remote"}},
	}
}

// run is the kind's resource, configured against the fake through endpoint.
func (k destroyReplayKind) run(t *testing.T, endpoint string, fake *fakeserver.Fake) *protocolRun {
	t.Helper()
	p := &aiProvider{version: "test", lookupEnv: envMap(saEnv(map[string]string{
		EnvVar(envClientID):     fake.Secrets["FAKE_CLIENT_ID"],
		EnvVar(envClientSecret): fake.Secrets["FAKE_CLIENT_SECRET"],
	}))}
	values := map[string]tftypes.Value{"region": str(formalRegion)}
	if !k.global {
		values["project"] = str(formalProject)
	}
	if k.id != "" {
		values["id"] = str(k.id)
	}
	if k.suffix == securityGroupResourceSuffix {
		values["ingress"] = ruleList(t, &securityGroupResource{}, "ingress", 1)
	}
	for name, v := range k.config {
		values[name] = v
	}
	run := newProtocolRunWithProvider(t, endpoint, k.suffix, values, nil, p)
	if len(k.nested) > 0 {
		var all map[string]tftypes.Value
		if err := run.config.As(&all); err != nil {
			t.Fatal(err)
		}
		for name, fields := range k.nested {
			dv := nullObjectWith(t, run.obj.AttributeTypes[name], fields)
			v, err := dv.Unmarshal(run.obj.AttributeTypes[name])
			if err != nil {
				t.Fatal(err)
			}
			all[name] = v
		}
		run.config = tftypes.NewValue(run.obj, all)
	}
	return run
}

// create applies the kind and returns its refreshed state.
func (k destroyReplayKind) create(t *testing.T, run *protocolRun) (tftypes.Value, []byte) {
	t.Helper()
	null := tftypes.NewValue(run.obj, nil)
	created := run.apply(t.Context(), null, run.plan(null, nil))
	if errs := diagnosticErrors(created.diags); len(errs) != 0 || created.state.IsNull() {
		t.Fatalf("creating the %s: %v", k.name, errs)
	}
	return run.read(created.state, created.private)
}

// createProxy forwards to the fake and keeps the create the fake answered
// 201 under collection, for another tool to send again.
type createProxy struct {
	t          *testing.T
	collection string
	sender     *formalProxy

	mu   sync.Mutex
	post formalRequest
}

func (p *createProxy) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	body, err := io.ReadAll(req.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	call := formalRequest{req.Method, req.URL.RequestURI(), req.Header.Clone(), body}
	reply, err := p.sender.send(req.Context(), call)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	if req.Method == http.MethodPost && req.URL.Path == p.collection && reply.status == http.StatusCreated {
		p.mu.Lock()
		p.post = call
		p.mu.Unlock()
	}
	for header, values := range reply.header {
		w.Header()[header] = values
	}
	w.WriteHeader(reply.status)
	if _, err := w.Write(reply.body); err != nil {
		p.t.Error(err)
	}
}

// A destroy reads its plan's refresh, then deletes by ID. If another tool
// replaces the object in between, the destroy must leave the other tool's
// object. TestAnInstanceGroupDestroyLeavesAGroupMadeSinceThePlan checks the
// instance group. This checks the other kinds the shared delete serves.
func TestADestroyLeavesAnObjectMadeSinceThePlan(t *testing.T) {
	if os.Getenv("FORMAL_REPLACEMENT_REPLAY") == "" {
		t.Skip("set FORMAL_REPLACEMENT_REPLAY=1 to run the destroy identity checks")
	}
	fake := startLifecycleFake(t)
	for _, kind := range destroyReplayKinds() {
		t.Run(kind.name, func(t *testing.T) { kind.replay(t, fake) })
	}
	t.Run("VPC security groups", func(t *testing.T) { vpcBindingReplay(t, fake) })
}

// replay makes the kind and its parents, has another tool replace it under
// the same ID, destroys it, and checks the other tool's object is left.
func (k destroyReplayKind) replay(t *testing.T, fake *fakeserver.Fake) {
	t.Helper()
	p := &createProxy{t: t, collection: k.collection,
		sender: &formalProxy{fake: fake, path: k.collection + "/" + k.id}}
	proxy := httptest.NewServer(p)
	defer proxy.Close()
	for _, parent := range k.parents {
		parent.create(t, parent.run(t, proxy.URL, fake))
	}
	for _, group := range k.groups {
		destroyReplayKind{name: "instance group " + group}.create(t, lifecycleGroupRun(t, proxy.URL, group, fake, 1, 1))
	}
	run := k.run(t, proxy.URL, fake)
	refreshed, private := k.create(t, run)
	ours, err := p.sender.inspect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	post := p.post
	p.mu.Unlock()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, proxy.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	theirs, err := replaceUnderTheID(req, p.sender, formalRequest{http.MethodGet, p.sender.path, post.header, nil}, post)
	if err != nil || theirs == ours.UID {
		t.Fatalf("another tool replacing the %s made UID %q beside ours %q: %v", k.name, theirs, ours.UID, err)
	}
	destroyed := run.destroy(refreshed, private)
	left, err := p.sender.inspect(t.Context())
	if err != nil || left.UID != theirs {
		t.Fatalf("the destroy planned for our %s left %q, want the other tool's %s untouched (errors %v, read error %v)",
			k.name, left.UID, theirs, diagnosticErrors(destroyed.diags), err)
	}
}

// vpcBindingReplay binds a security group to an instance group's VPC. Before
// the destroy, another tool remakes the group, which makes a new VPC under
// the same ID, and binds the same security group there. Only the UID tells
// the VPCs apart. The destroy, which would return our VPC to its default
// group, must leave theirs bound.
func vpcBindingReplay(t *testing.T, fake *fakeserver.Fake) {
	t.Helper()
	const group, vpc = "formal-binding", "vpc-formal-binding"
	p := &createProxy{t: t, collection: formalGroupCollection,
		sender: &formalProxy{fake: fake, path: formalProjectPath + "/networking/vpcs/" + vpc}}
	proxy := httptest.NewServer(p)
	defer proxy.Close()
	groupRun := lifecycleGroupRun(t, proxy.URL, group, fake, 1, 1)
	destroyReplayKind{name: "instance group"}.create(t, groupRun)
	sg := destroyReplayKind{name: "security group", suffix: securityGroupResourceSuffix, id: "formal-binding-group"}
	sg.create(t, sg.run(t, proxy.URL, fake))
	binding := destroyReplayKind{name: "VPC security groups", suffix: vpcSecurityGroupsResourceSuffix,
		config: map[string]tftypes.Value{"vpc": str(vpc), "security_groups": tftypes.NewValue(
			tftypes.List{ElementType: tftypes.String}, []tftypes.Value{str("formal-binding-group")})}}
	run := binding.run(t, proxy.URL, fake)
	refreshed, private := binding.create(t, run)
	ours := boundVPC(t, p.sender)
	p.mu.Lock()
	post := p.post
	p.mu.Unlock()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, proxy.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	groupPath := formalGroupCollection + "/" + group
	if _, err = replaceUnderTheID(req, p.sender, formalRequest{http.MethodGet, groupPath, post.header, nil}, post); err != nil {
		t.Fatalf("another tool remaking the instance group: %v", err)
	}
	bind := formalRequest{http.MethodPost, p.sender.path, post.header, []byte(`{"securityGroups":["formal-binding-group"]}`)}
	if reply, err := p.sender.send(t.Context(), bind); err != nil || reply.status >= 300 {
		t.Fatalf("another tool binding the group: %v %s", err, reply.body)
	}
	theirs := boundVPC(t, p.sender)
	if theirs.UID == ours.UID {
		t.Fatalf("the remade VPC kept UID %s, want a new one", ours.UID)
	}
	destroyed := run.destroy(refreshed, private)
	left := boundVPC(t, p.sender)
	if left.UID != theirs.UID || !slices.Equal(left.SecurityGroups, []string{"formal-binding-group"}) {
		t.Fatalf("the destroy planned for our VPC's binding left %s bound to %v, want the other tool's %s still bound to the group (errors %v)",
			left.UID, left.SecurityGroups, theirs.UID, diagnosticErrors(destroyed.diags))
	}
}

type vpcRow struct {
	UID            string
	SecurityGroups []string
}

func boundVPC(t *testing.T, sender *formalProxy) vpcRow {
	t.Helper()
	reply, err := sender.send(t.Context(), formalRequest{http.MethodGet, "/_harness/store" + sender.path, sender.ownerHeader(), nil})
	if err != nil || reply.status != http.StatusOK {
		t.Fatalf("reading the VPC: %v %s", err, reply.body)
	}
	var row vpcRow
	if err := json.Unmarshal(reply.body, &row); err != nil {
		t.Fatal(err)
	}
	return row
}
