package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/fakeserver"
)

const (
	formalRegion     = "us-texas-1"
	formalProject    = "demo"
	formalCollection = "/v1/regions/" + formalRegion + "/projects/" + formalProject + "/compute/clusters"
	formalToken      = "formal-replay-owned"
	formalForeign    = "formal-replay-foreign"
)

type formalPoint struct {
	Action, Phase                  string
	Held, Outstanding, ReadbackUID int
	Remote                         struct {
		State string
		UID   int
		Tag   bool
	}
}

type formalCase struct {
	Name, Family string
	Trace        []formalPoint
}

type formalPost struct {
	outcome string
	status  int
	before  []formalPoint
}

type formalStage struct {
	posts                 []formalPost
	beforeRead            map[int][]formalPoint
	between               []formalPoint
	requests              []formalExchange
	end                   formalPoint
	interruption          string
	interruptAfterPosts   int
	provisional, wrongUID bool
}

// stages projects model actions onto provider HTTP calls and environment
// actions. Polls that repeat a model state are observed but do not move it.
func (c formalCase) stages(t *testing.T) []formalStage {
	t.Helper()
	stages := []formalStage{newFormalStage()}
	for i, point := range c.Trace[1:] {
		before := c.Trace[i]
		stage := &stages[len(stages)-1]
		stage.end = point
		if point.Action == "Reapply" {
			stage.end = before
			stages = append(stages, newFormalStage())
			continue
		}
		if !stage.project(before, point) {
			t.Fatalf("no protocol projection for %s", point.Action)
		}
	}
	return stages
}

func newFormalStage() formalStage { return formalStage{beforeRead: make(map[int][]formalPoint)} }

// project adds one model step other than Reapply to the stage, and reports
// false for an action it has no projection for.
func (s *formalStage) project(before, point formalPoint) bool {
	switch point.Action {
	case "Send":
		s.posts = append(s.posts, formalPost{})
		s.requests = append(s.requests, formalExchange{method: http.MethodPost})
	case "Receive", "LoseAnswer":
		s.answer(before, point)
	case "KillRunner", "KeepInterrupted":
		s.interruption = point.Action
		s.interruptAfterPosts = len(s.posts)
		if before.Phase == "wire" {
			s.posts[len(s.posts)-1].outcome = "hold"
		}
	case "DeliverLate":
		s.deliverLate(before, point)
	case "CancelOperation", "PlatformProgress":
		s.platformStep(before, point)
	case "Lookup":
		status := http.StatusOK
		if before.Remote.State == "absent" {
			status = http.StatusNotFound
		}
		s.requests = append(s.requests, formalExchange{method: http.MethodGet, status: status})
	case "ReadbackIdentity":
		s.wrongUID = point.ReadbackUID != point.Remote.UID
	case "ObserveReady", "ConfirmReady", "RejectReadback", "KeepCancelled", "RecordFailure":
	default:
		return false
	}
	return true
}

func (s *formalStage) answer(before, point formalPoint) {
	post := &s.posts[len(s.posts)-1]
	post.outcome = "forward"
	post.status = http.StatusConflict
	if before.Remote.UID == 0 && before.Remote.State == "absent" {
		post.status = http.StatusCreated
	}
	if point.Action != "LoseAnswer" {
		return
	}
	switch {
	case before.Remote.UID != point.Remote.UID:
		post.outcome = "lose-response"
	case before.Outstanding < point.Outstanding:
		post.outcome = "queue"
	default:
		post.outcome = "drop"
	}
}

func (s *formalStage) deliverLate(before, point formalPoint) {
	switch before.Phase {
	case "wire":
		last := &s.posts[len(s.posts)-1]
		last.before = append(last.before, point)
	case "stopped":
		s.between = append(s.between, point)
	default:
		s.beforeRead[len(s.posts)] = append(s.beforeRead[len(s.posts)], point)
	}
}

func (s *formalStage) platformStep(before, point formalPoint) {
	if before.Phase == "stopped" {
		s.between = append(s.between, point)
	} else if point.Action == "CancelOperation" {
		s.beforeRead[len(s.posts)] = append(s.beforeRead[len(s.posts)], point)
	}
	s.provisional = s.provisional || point.Remote.State == "provisional"
}

type formalRow struct {
	UID, State, StateReason string
	Tags                    map[string]string
	Operation               struct{ ExecutionID, Status string }
}

func (r formalRow) lifecycle() string {
	switch {
	case r.State == "failed" && r.StateReason == "CANCELLED":
		return "cancelled"
	case r.State == "failed" && r.StateReason == "TIMEOUT":
		return "provisional"
	case r.State == "creating" && r.Operation.Status == "cancelling":
		return "cancelling"
	default:
		return r.State
	}
}

type formalRequest struct {
	method, path string
	header       http.Header
	body         []byte
}

type formalReply struct {
	status int
	header http.Header
	body   []byte
}

func (r formalReply) row() (formalRow, error) {
	var row formalRow
	if err := json.Unmarshal(r.body, &row); err != nil {
		return formalRow{}, err
	}
	if row.UID == "" {
		return formalRow{}, fmt.Errorf("fake reply %d has no cluster UID", r.status)
	}
	return row, nil
}

type formalExchange struct {
	method, stage string
	status        int
	row           formalRow
}

type formalProxy struct {
	mu             sync.Mutex
	fake           *fakeserver.Fake
	path           string
	pending        []formalRequest
	admittedAuth   string
	admissions     []formalRow
	exchanges      []formalExchange
	current        *formalStage
	interrupt      context.CancelFunc
	postIndex      int
	exchangeStart  int
	interrupted    bool
	sawActive      bool
	servedWrongUID bool
	calm           bool // pass every call through, for the next plain apply
	calmDeletes    int  // DELETEs on the cluster sent while calm
	err            error
	plant          bool
}

func (p *formalProxy) send(ctx context.Context, request formalRequest) (formalReply, error) {
	req, err := http.NewRequestWithContext(ctx, request.method, p.fake.URL+request.path, bytes.NewReader(request.body))
	if err != nil {
		return formalReply{}, err
	}
	req.Header = request.header.Clone()
	resp, err := formalClient.Do(req)
	if err != nil {
		return formalReply{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	return formalReply{resp.StatusCode, resp.Header, body}, err
}

func (p *formalProxy) forward(ctx context.Context, req formalRequest, stage string) (formalReply, error) {
	resp, err := p.send(ctx, req)
	if err != nil {
		return formalReply{}, err
	}
	entry := formalExchange{method: req.method, stage: stage, status: resp.status}
	if resp.status == http.StatusCreated || req.path == p.path && resp.status == http.StatusOK {
		entry.row, err = resp.row()
		if err != nil {
			return formalReply{}, err
		}
		if resp.status == http.StatusCreated {
			p.admissions = append(p.admissions, entry.row)
			p.admittedAuth = req.header.Get("Authorization")
		}
	}
	p.exchanges = append(p.exchanges, entry)
	return resp, nil
}

func (p *formalProxy) ownerHeader() http.Header {
	return http.Header{"Authorization": {"Bearer " + p.fake.Secrets["FAKE_OWNER_TOKEN"]},
		"Content-Type": {"application/json"}}
}

func (p *formalProxy) platform(ctx context.Context, point formalPoint) error {
	switch point.Action {
	case "DeliverLate":
		return p.deliverHeld(ctx, point)
	case "CancelOperation":
		return p.cancelAdmitted(ctx)
	case "PlatformProgress":
		return p.awaitPlatform(ctx, point)
	default:
		return fmt.Errorf("unexpected environment action %q", point.Action)
	}
}

func (p *formalProxy) deliverHeld(ctx context.Context, point formalPoint) error {
	if len(p.pending) == 0 {
		return fmt.Errorf("model delivered a request that the proxy never held")
	}
	request := p.pending[0]
	p.pending = p.pending[1:]
	if point.Remote.UID == 0 {
		p.exchanges = append(p.exchanges, formalExchange{method: http.MethodPost, stage: "expired"})
		return nil
	}
	wanted := http.StatusCreated
	if len(p.admissions) != 0 {
		wanted = http.StatusConflict
	}
	return p.expectPost(ctx, request, "late", wanted)
}

func (p *formalProxy) cancelAdmitted(ctx context.Context) error {
	if len(p.admissions) != 1 || p.admissions[0].Operation.ExecutionID == "" {
		return fmt.Errorf("no admitted operation to cancel")
	}
	body, err := json.Marshal(map[string]string{"executionId": p.admissions[0].Operation.ExecutionID})
	if err != nil {
		return err
	}
	header := http.Header{"Authorization": {p.admittedAuth}, "Content-Type": {"application/json"}}
	reply, err := p.send(ctx, formalRequest{http.MethodPost, p.path + "/cancel", header, body})
	if err == nil && reply.status != http.StatusAccepted {
		return fmt.Errorf("platform cancel answered %d, want 202", reply.status)
	}
	p.exchanges = append(p.exchanges, formalExchange{method: http.MethodPost, stage: "cancel", status: reply.status})
	return err
}

func (p *formalProxy) awaitPlatform(ctx context.Context, point formalPoint) error {
	for range 60 {
		row, err := p.inspect(ctx)
		if err != nil || row.lifecycle() == point.Remote.State {
			return err
		}
	}
	return fmt.Errorf("platform did not reach %q before reapply", point.Remote.State)
}

func (p *formalProxy) inspect(ctx context.Context) (formalRow, error) {
	reply, err := p.send(ctx, formalRequest{http.MethodGet, "/_harness/store" + p.path, p.ownerHeader(), nil})
	if err != nil || reply.status == http.StatusNotFound {
		return formalRow{}, err
	}
	return reply.row()
}

func (p *formalProxy) expectPost(ctx context.Context, req formalRequest, label string, status int) error {
	resp, err := p.forward(ctx, req, label)
	if err == nil && resp.status != status {
		return fmt.Errorf("%s create answered %d, model wanted %d", label, resp.status, status)
	}
	return err
}

func (p *formalProxy) sendPost(ctx context.Context, req formalRequest, post formalPost) (formalReply, bool, error) {
	for _, point := range post.before {
		if err := p.platform(ctx, point); err != nil {
			return formalReply{}, false, err
		}
	}
	if p.plant {
		var body map[string]json.RawMessage
		if err := json.Unmarshal(req.body, &body); err != nil {
			return formalReply{}, false, err
		}
		delete(body, "tags")
		var err error
		req.body, err = json.Marshal(body)
		if err != nil {
			return formalReply{}, false, err
		}
	}
	switch post.outcome {
	case "hold":
		p.interrupted = true
		p.interrupt()
		fallthrough
	case "queue":
		p.pending = append(p.pending, req)
		fallthrough
	case "drop":
		p.exchanges = append(p.exchanges, formalExchange{method: http.MethodPost, stage: post.outcome})
		return formalReply{}, true, nil
	case "forward", "lose-response":
		resp, err := p.forward(ctx, req, post.outcome)
		if err == nil && resp.status != post.status {
			err = fmt.Errorf("create answered %d, model wanted %d", resp.status, post.status)
		}
		return resp, post.outcome == "lose-response", err
	default:
		return formalReply{}, false, fmt.Errorf("create has no scripted outcome")
	}
}

func (p *formalProxy) handle(req *http.Request) (formalReply, bool, error) {
	body, err := readRequestBody(req)
	if err != nil {
		return formalReply{}, false, err
	}
	sent := formalRequest{req.Method, req.URL.RequestURI(), req.Header, body}
	switch {
	case p.calm:
		if req.Method == http.MethodDelete && req.URL.Path == p.path {
			p.calmDeletes++
		}
		reply, sendErr := p.send(req.Context(), sent)
		return reply, false, sendErr
	case req.Method == http.MethodPost && req.URL.Path == formalCollection && p.current != nil:
		return p.scriptedPost(req.Context(), sent)
	case req.URL.Path == p.path && req.Method != http.MethodGet:
		return formalReply{}, false, fmt.Errorf("unexpected %s on cluster", req.Method)
	case req.URL.Path != p.path || p.current == nil:
		reply, sendErr := p.send(req.Context(), sent)
		return reply, false, sendErr
	}
	return p.poll(req.Context(), sent)
}

func readRequestBody(req *http.Request) ([]byte, error) {
	if req.Body == nil {
		return nil, nil
	}
	return io.ReadAll(req.Body)
}

func (p *formalProxy) scriptedPost(ctx context.Context, sent formalRequest) (formalReply, bool, error) {
	if p.postIndex >= len(p.current.posts) {
		return formalReply{}, false, fmt.Errorf("provider sent an extra create")
	}
	post := p.current.posts[p.postIndex]
	p.postIndex++
	return p.sendPost(ctx, sent, post)
}

func (p *formalProxy) poll(ctx context.Context, sent formalRequest) (formalReply, bool, error) {
	for _, point := range p.current.beforeRead[p.postIndex] {
		if err := p.platform(ctx, point); err != nil {
			return formalReply{}, false, err
		}
	}
	delete(p.current.beforeRead, p.postIndex)
	if !p.interrupted && p.current.interruption != "" && p.postIndex == p.current.interruptAfterPosts {
		// The POST already returned the UID. Interrupt before the first
		// poll's response leaves the proxy, as the protocol controls do.
		p.interrupted = true
		p.interrupt()
		p.exchanges = append(p.exchanges, formalExchange{method: http.MethodGet, stage: "interrupted"})
		return formalReply{}, true, nil
	}
	reply, err := p.forward(ctx, sent, "poll")
	if err == nil && p.current.wrongUID && reply.status == http.StatusOK {
		err = p.serveWrongUID(&reply)
	}
	return reply, false, err
}

// serveWrongUID swaps the UID in the first read after one that saw the
// cluster active.
func (p *formalProxy) serveWrongUID(reply *formalReply) error {
	var err error
	if p.sawActive && !p.servedWrongUID {
		p.servedWrongUID = true
		err = wrongReadbackUID(reply)
	}
	p.sawActive = p.sawActive || p.exchanges[len(p.exchanges)-1].row.State == "active"
	return err
}

// formalClient has a connection pool of its own, apart from the one
// http.DefaultTransport shares across the process.
var formalClient = &http.Client{Transport: NewPlatformTransport()}

// dropConnection ends a request with no answer, as a cut connection does: the
// client reads EOF. The handler returns right after it.
func dropConnection(w http.ResponseWriter, failed *error) {
	conn, _, err := http.NewResponseController(w).Hijack()
	if err == nil {
		err = conn.Close()
	}
	if err != nil && *failed == nil {
		*failed = err
	}
}

func wrongReadbackUID(reply *formalReply) error {
	var body map[string]json.RawMessage
	if err := json.Unmarshal(reply.body, &body); err != nil {
		return err
	}
	body["uid"] = json.RawMessage(`"00000000-ffff-4000-8000-ffffffffffff"`)
	var err error
	reply.body, err = json.Marshal(body)
	reply.header.Set("Content-Length", fmt.Sprint(len(reply.body)))
	return err
}

func (p *formalProxy) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	reply, drop, err := p.handle(req)
	if err != nil {
		p.err = err
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if drop {
		dropConnection(w, &p.err)
		return
	}
	for key, values := range reply.header {
		w.Header()[key] = values
	}
	w.WriteHeader(reply.status)
	if _, err = w.Write(reply.body); err != nil {
		p.err = err
	}
}

func TestClusterCreateModelReplay(t *testing.T) {
	path := os.Getenv("FORMAL_REPLAY_JSON")
	if path == "" {
		t.Skip("set FORMAL_TLA_JAR and run go test ./formal, which replays these")
	}
	// Match the loopback acceptance suite's controlled failure window.
	window := ProvisionalFailureWindow
	ProvisionalFailureWindow = 2 * time.Second
	t.Cleanup(func() { ProvisionalFailureWindow = window })
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var input struct {
		Seed  int
		Cases []formalCase
	}
	if err = json.Unmarshal(data, &input); err != nil || len(input.Cases) == 0 {
		t.Fatalf("read model replay: %v", err)
	}
	dir := t.TempDir()
	bin, err := fakeserver.Build(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	fake, err := fakeserver.Start(fakeserver.Options{Bin: bin, SecretsFile: filepath.Join(dir, "creds"),
		URLFile: filepath.Join(dir, "url"), Log: io.Discard, Owned: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := fake.Kill(); err != nil {
			t.Error(err)
		}
	})
	for i, c := range input.Cases {
		t.Run(c.Name, func(t *testing.T) {
			if len(c.Trace) < 2 || c.Trace[0].Action != "Init" {
				t.Fatal("expected a trace from Init to a terminal state")
			}
			id := fmt.Sprintf("formal-%05d", i)
			p := &formalProxy{fake: fake, path: formalCollection + "/" + id,
				plant: os.Getenv("FORMAL_REPLAY_PLANT") == "omit-token"}
			server := httptest.NewServer(p)
			t.Cleanup(server.Close)
			t.Logf("seed %d, %s: %+v", input.Seed, c.Name, c.Trace)
			c.replay(t, server.URL, id, p)
		})
	}
}

func (c formalCase) replay(t *testing.T, endpoint, id string, p *formalProxy) {
	t.Helper()
	newRun := formalClusterRun(t, endpoint, id, p, formalDisplay(c.Family))
	run := newRun(formalToken)
	null := tftypes.NewValue(run.obj, nil)
	var seed applied
	if c.Trace[0].Remote.State == "active" {
		foreign := newRun(formalForeign)
		seed = foreign.apply(t.Context(), null, foreign.plan(null, nil))
		if errs := diagnosticErrors(seed.diags); len(errs) != 0 || protoStateOf(t, seed.state) != "active" {
			t.Fatalf("seed foreign cluster: %v", errs)
		}
	}
	current := applied{state: null}
	for index, stage := range c.stages(t) {
		if index > 0 {
			run = newRun(formalToken)
		}
		current = p.runStage(t, run, current, stage)
		if err := p.checkStage(t, current, stage); err != nil {
			t.Fatalf("apply %d: %v\nprotocol:\n%sdiagnostics: %s", index+1, err, p.protocol(), protoDiagText(current.diags))
		}
		if stage.end.Phase == "failed" {
			checkFailurePlansReplacement(t, run, current)
		}
	}
	if end := c.Trace[len(c.Trace)-1].Phase; createStops[end] {
		// The fake keys a lasting fault on the display name, so the calm run
		// leaves the marker out: the fault has cleared, as the rule assumes.
		p.nextPlainApply(t, formalClusterRun(t, endpoint, id, p, formalDisplay("")), current, end, seed)
	}
}

func formalDisplay(family string) string {
	display := "fake-creates-slowly"
	switch family {
	case "completion-wins":
		display += " fake-cancel-loses"
	case "persistent-failure":
		display += " fake-create-fails"
	case "provisional-failure":
		display += " fake-watchdog-fails"
	}
	return display
}

func formalClusterRun(t *testing.T, endpoint, id string, p *formalProxy, display string) func(token string) *protocolRun {
	t.Helper()
	return func(token string) *protocolRun {
		values := map[string]tftypes.Value{
			"id": str(id), "project": str(formalProject), "region": str(formalRegion),
			"cluster_type": str("/v1/regions/" + formalRegion + "/compute/cluster-types/gpu-training"),
			"display_name": str(display), createTokenAttribute: str(token), onCreateTimeoutAttribute: str(createTimeoutKeeps),
		}
		provider := &aiProvider{version: "test", lookupEnv: envMap(saEnv(map[string]string{
			EnvVar(envClientID): p.fake.Secrets["FAKE_CLIENT_ID"], EnvVar(envClientSecret): p.fake.Secrets["FAKE_CLIENT_SECRET"],
		}))}
		return newProtocolRunWithProvider(t, endpoint, clusterResourceSuffix, values, map[string]string{"create": "4s"}, provider)
	}
}

func checkFailurePlansReplacement(t *testing.T, run *protocolRun, current applied) {
	t.Helper()
	refreshed, private := run.read(current.state, current.private)
	if protoStateOf(t, refreshed) != "failed" || len(run.plan(refreshed, private).replace) == 0 {
		t.Fatal("the refreshed failure record did not plan replacement")
	}
}

func (p *formalProxy) protocol() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var trace strings.Builder
	var previous string
	for _, exchange := range p.exchanges {
		row := exchange.row
		line := fmt.Sprintf("%s %s -> %d uid=%s state=%s reason=%s operation=%s\n", exchange.method,
			exchange.stage, exchange.status, row.UID, row.State, row.StateReason, row.Operation.Status)
		if line != previous {
			trace.WriteString(line)
		}
		previous = line
	}
	return trace.String()
}

func (p *formalProxy) runStage(t *testing.T, run *protocolRun, current applied, stage formalStage) applied {
	t.Helper()
	if stage.interruption == "KillRunner" && len(stage.posts) == 0 {
		return current
	}
	prior, private := current.state, current.private
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	p.mu.Lock()
	p.current, p.interrupt, p.postIndex, p.interrupted, p.err = nil, cancel, 0, false, nil
	p.sawActive, p.servedWrongUID = false, false
	p.exchangeStart = len(p.exchanges)
	if !prior.IsNull() {
		p.current = &stage
	}
	p.mu.Unlock()
	if !prior.IsNull() {
		prior, private = run.read(prior, private)
	}
	plan := run.plan(prior, private)
	if len(plan.replace) != 0 {
		t.Fatalf("unexpected replacement in the model replay: %v", plan.replace)
	}
	p.mu.Lock()
	p.current = &stage
	p.mu.Unlock()
	result := applied{state: prior, private: private}
	if !plan.state.Equal(prior) {
		result = run.apply(ctx, prior, plan)
		if !result.state.IsNull() && len(diagnosticErrors(result.diags)) == 0 {
			conforms(t, plan.state, result.state)
		}
	}
	p.mu.Lock()
	p.current, p.interrupt = nil, nil
	if stage.interruption == "KillRunner" {
		result = applied{state: tftypes.NewValue(run.obj, nil)}
	}
	p.mu.Unlock()
	return result
}

func (p *formalProxy) checkStage(t *testing.T, result applied, stage formalStage) error {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return p.err
	}
	if p.postIndex != len(stage.posts) {
		return fmt.Errorf("provider sent %d creates, model wanted %d", p.postIndex, len(stage.posts))
	}
	if len(stage.beforeRead) != 0 || stage.wrongUID && !p.servedWrongUID {
		return fmt.Errorf("provider did not reach the scheduled read fault")
	}
	if err := p.checkRequests(stage.requests); err != nil {
		return err
	}
	for _, point := range stage.between {
		if err := p.platform(t.Context(), point); err != nil {
			return err
		}
	}
	if len(p.admissions) != stage.end.Remote.UID {
		return fmt.Errorf("NoDuplicate/admission: fake admitted %d creates, model wanted %d", len(p.admissions), stage.end.Remote.UID)
	}
	if len(p.pending) != stage.end.Outstanding {
		return fmt.Errorf("proxy held %d requests, model wanted %d", len(p.pending), stage.end.Outstanding)
	}
	if !result.state.IsNull() != (stage.end.Held != 0) {
		return fmt.Errorf("state presence differs from the model's held UID %d", stage.end.Held)
	}
	if len(p.admissions) == 1 && p.admissions[0].Tags[createTokenTag()] != formalToken && stage.end.Held == 0 {
		return fmt.Errorf("NoOrphan: admitted cluster has neither a held UID nor the durable tag")
	}
	return p.checkOutcome(t, result, stage)
}

func (p *formalProxy) checkRequests(wanted []formalExchange) error {
	for _, got := range p.exchanges[p.exchangeStart:] {
		if len(wanted) == 0 {
			break
		}
		if got.stage == "late" || got.stage == "expired" || got.stage == "cancel" {
			continue
		}
		next := wanted[0]
		if got.method != next.method || next.status != 0 && got.status != next.status {
			return fmt.Errorf("ordered protocol call %s -> %d, model wanted %s -> %d", got.method, got.status, next.method, next.status)
		}
		wanted = wanted[1:]
	}
	if len(wanted) != 0 {
		return fmt.Errorf("provider did not complete the model's ordered send and lookup calls")
	}
	return nil
}

func (p *formalProxy) checkOutcome(t *testing.T, result applied, stage formalStage) error {
	t.Helper()
	want := stage.end.Phase
	if err := checkTerminalDiagnostics(want, result); err != nil {
		return err
	}
	if stage.end.Held != 0 {
		if err := p.checkHeld(t, result, want); err != nil {
			return err
		}
	}
	if want == "stopped" {
		return nil
	}
	return p.checkPlatformOutcome(t, stage)
}

func checkTerminalDiagnostics(want string, result applied) error {
	errs := diagnosticErrors(result.diags)
	switch want {
	case "refused", "exhausted":
		if len(errs) == 0 {
			return fmt.Errorf("model ended %s but provider diagnostics succeeded", want)
		}
	case "done", "kept", "failed", "stopped", "identity-unconfirmed":
		if len(errs) != 0 {
			return fmt.Errorf("model ended %s but provider rejected: %v", want, errs)
		}
	default:
		return fmt.Errorf("model ended at nonterminal phase %s", want)
	}
	if want == "identity-unconfirmed" && !strings.Contains(protoDiagText(result.diags), "Could not confirm the cluster after create") {
		return fmt.Errorf("the mismatched readback was not reported as unconfirmed")
	}
	return nil
}

func (p *formalProxy) checkPlatformOutcome(t *testing.T, stage formalStage) error {
	t.Helper()
	want := stage.end.Phase
	row, err := p.inspect(t.Context())
	if err != nil {
		return err
	}
	if want == "exhausted" && row.UID == "" {
		return nil
	}
	if want == "refused" && (row.UID == "" || row.Tags[createTokenTag()] != formalForeign) {
		return fmt.Errorf("foreign refusal did not preserve the foreign cluster")
	}
	if row.lifecycle() != stage.end.Remote.State {
		return fmt.Errorf("platform state %q, model wanted %q", row.lifecycle(), stage.end.Remote.State)
	}
	if stage.provisional && !p.sawProvisional() {
		return fmt.Errorf("platform never exhibited the modeled provisional failure")
	}
	return nil
}

func (p *formalProxy) sawProvisional() bool {
	for _, exchange := range p.exchanges {
		if exchange.row.lifecycle() == "provisional" {
			return true
		}
	}
	return false
}

func (p *formalProxy) checkHeld(t *testing.T, result applied, phase string) error {
	t.Helper()
	var attrs map[string]tftypes.Value
	if err := result.state.As(&attrs); err != nil {
		return err
	}
	var uid string
	if err := attrs["uid"].As(&uid); err != nil {
		return err
	}
	if uid != p.admissions[0].UID {
		return fmt.Errorf("Terraform held UID %q, expected admitted UID %q", uid, p.admissions[0].UID)
	}
	var private map[string][]byte
	if err := json.Unmarshal(result.private, &private); err != nil {
		return err
	}
	var record createRecord
	if err := json.Unmarshal(private[createRecordKey.name], &record); err != nil {
		return fmt.Errorf("read held create record: %w", err)
	}
	if record.UID != uid || !record.TokenSent {
		return fmt.Errorf("the create record did not hold the durable UID")
	}
	if phase == "failed" {
		if !record.failed() {
			return fmt.Errorf("the retained record did not classify the failed create")
		}
		// RecordFailure is the private failure evidence. The next refresh
		// projects the remote lifecycle state for a replacement plan.
		return nil
	}
	state := protoStateOf(t, result.state)
	wanted := map[string]string{"done": "active", "kept": "failed", "stopped": "creating"}[phase]
	if state != wanted {
		return fmt.Errorf("Terraform state %q, model phase %s wanted %q", state, phase, wanted)
	}
	return nil
}

// createStops are the phases a create run can stop in that aren't the goal.
var createStops = map[string]bool{"refused": true, "exhausted": true, "failed": true, "identity-unconfirmed": true}

// nextPlainApply is the rule for a stop in a plain pipeline: the next plain apply,
// with nothing scripted and no untaint, import, refresh-only or state edit,
// reaches the goal. A refusal must leave the other tool's cluster alone, and
// once it's gone the next apply creates ours. Then a refresh and plan change
// nothing, and state holds the live cluster's UID.
func (p *formalProxy) nextPlainApply(t *testing.T, newRun func(string) *protocolRun, current applied, phase string, seed applied) {
	t.Helper()
	run := newRun(formalToken)
	if phase == "identity-unconfirmed" {
		p.nameReuse(t, newRun, current)
		return
	}
	before, err := p.inspect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	p.calm, p.current = true, nil
	p.mu.Unlock()
	prior, private := current.state, current.private
	if !prior.IsNull() {
		prior, private = run.read(prior, private)
	}
	result := plainApply(t, run, prior, private)
	errs := diagnosticErrors(result.diags)
	if phase == "refused" {
		p.afterRefusal(t, newRun, result, before.UID, seed)
		return
	}
	if len(errs) != 0 || result.state.IsNull() {
		t.Fatalf("after the %s stop, the next plain apply didn't reach the goal: %v\n%s", phase, errs, protoDiagText(result.diags))
	}
	p.checkConverged(t, run, result, phase)
}

func (p *formalProxy) checkConverged(t *testing.T, run *protocolRun, result applied, phase string) {
	t.Helper()
	again, private := run.read(result.state, result.private)
	if plan := run.plan(again, private); !plan.state.Equal(again) || len(plan.replace) != 0 {
		t.Fatalf("after the %s stop and the next plain apply, a plan still has changes (replace %v)", phase, plan.replace)
	}
	live, err := p.inspect(t.Context())
	var attrs map[string]tftypes.Value
	var uid string
	if err == nil {
		err = again.As(&attrs)
	}
	if err == nil {
		err = attrs["uid"].As(&uid)
	}
	if err != nil || uid != live.UID || live.State != "active" {
		t.Fatalf("after the %s stop and the next plain apply, state holds UID %q, the cluster is %q %s (%v)", phase, uid, live.UID, live.State, err)
	}
}

// nameReuse is the rule for an identity-unconfirmed stop: name
// reuse without adoption or deletion of the replacement cluster. Another
// tool's cluster takes the ID. From the stop's state a plain apply refuses,
// and a plain destroy completes with a warning and sends no DELETE. Neither
// takes its UID into state or deletes it. Once it's gone, the next apply
// creates ours.
func (p *formalProxy) nameReuse(t *testing.T, newRun func(string) *protocolRun, current applied) {
	t.Helper()
	p.mu.Lock()
	p.calm, p.current = true, nil
	p.mu.Unlock()
	if gone := newRun(formalToken).destroy(current.state, current.private); len(diagnosticErrors(gone.diags)) != 0 {
		t.Fatalf("removing our cluster to set up the reuse: %s", protoDiagText(gone.diags))
	}
	foreignRun := newRun(formalForeign)
	null := tftypes.NewValue(foreignRun.obj, nil)
	foreign := foreignRun.apply(t.Context(), null, foreignRun.plan(null, nil))
	theirs, err := p.inspect(t.Context())
	if len(diagnosticErrors(foreign.diags)) != 0 || err != nil || theirs.UID == "" {
		t.Fatalf("another tool reusing the name: %v %s", err, protoDiagText(foreign.diags))
	}
	run := newRun(formalToken)
	prior, private := run.read(current.state, current.private)
	applyResult := plainApply(t, run, prior, private)
	p.checkLeftAlone(t, "plain apply", applyResult, theirs.UID, true)
	p.mu.Lock()
	p.calmDeletes = 0
	p.mu.Unlock()
	destroyResult := newRun(formalToken).destroy(current.state, current.private)
	p.checkLeftAlone(t, "plain destroy", destroyResult, theirs.UID, false)
	p.checkDestroyLeftIt(t, destroyResult)
	if gone := foreignRun.destroy(foreign.state, foreign.private); len(diagnosticErrors(gone.diags)) != 0 {
		t.Fatalf("the other tool removing its cluster: %s", protoDiagText(gone.diags))
	}
	again := newRun(formalToken)
	result := plainApply(t, again, applyResult.state, applyResult.private)
	if errs := diagnosticErrors(result.diags); len(errs) != 0 || result.state.IsNull() {
		t.Fatalf("after the other tool's cluster was removed, the next plain apply didn't reach the goal: %v", errs)
	}
	p.checkConverged(t, again, result, "identity-unconfirmed")
}

// checkLeftAlone fails unless the other tool's cluster is still there with
// its UID, state doesn't hold that UID, and the run said why. An apply must
// refuse with an error. A destroy may drop the resource with a warning.
func (p *formalProxy) checkLeftAlone(t *testing.T, label string, result applied, theirs string, mustRefuse bool) {
	t.Helper()
	live, err := p.inspect(t.Context())
	if err != nil || live.UID != theirs {
		t.Fatalf("the %s after the name was reused deleted or replaced the other tool's cluster: now %q (%v)", label, live.UID, err)
	}
	if !result.state.IsNull() {
		var attrs map[string]tftypes.Value
		var uid string
		if result.state.As(&attrs) == nil && attrs["uid"].As(&uid) == nil && uid == theirs {
			t.Fatalf("the %s after the name was reused adopted the other tool's cluster %s", label, theirs)
		}
	}
	if mustRefuse && len(diagnosticErrors(result.diags)) == 0 {
		t.Fatalf("the %s after the name was reused didn't refuse: %s", label, protoDiagText(result.diags))
	}
	if len(result.diags) == 0 {
		t.Fatalf("the %s after the name was reused said nothing about it", label)
	}
	t.Logf("%s after the name was reused: %s", label, protoDiagText(result.diags))
}

// plainApply runs one terraform apply on prior: a replacement is a destroy
// then a create, as Terraform core runs it, and anything else is one call.
func plainApply(t *testing.T, run *protocolRun, prior tftypes.Value, private []byte) applied {
	t.Helper()
	plan := run.plan(prior, private)
	if len(plan.replace) == 0 {
		return run.apply(t.Context(), prior, plan)
	}
	if gone := run.destroy(prior, private); len(diagnosticErrors(gone.diags)) != 0 {
		return gone
	}
	null := tftypes.NewValue(run.obj, nil)
	return run.apply(t.Context(), null, run.plan(null, nil))
}

// afterRefusal checks the refused apply left the other tool's cluster as it
// was and took nothing into state. Then that cluster goes, and the next plain
// apply, from the state and private data the refused apply left, creates ours.
func (p *formalProxy) afterRefusal(t *testing.T, newRun func(string) *protocolRun, refused applied, theirs string, seed applied) {
	t.Helper()
	after, err := p.inspect(t.Context())
	if len(diagnosticErrors(refused.diags)) == 0 || !refused.state.IsNull() || err != nil || after.UID != theirs {
		t.Fatalf("after the refused stop, the next plain apply took or touched the other tool's cluster: %s, read %v", protoDiagText(refused.diags), err)
	}
	if gone := newRun(formalForeign).destroy(seed.state, seed.private); len(diagnosticErrors(gone.diags)) != 0 {
		t.Fatalf("the other tool removing its cluster: %s", protoDiagText(gone.diags))
	}
	run := newRun(formalToken)
	result := plainApply(t, run, refused.state, refused.private)
	if errs := diagnosticErrors(result.diags); len(errs) != 0 || result.state.IsNull() {
		t.Fatalf("after the refused stop and the other tool's cluster was removed, the next plain apply didn't reach the goal: %v", errs)
	}
	p.checkConverged(t, run, result, "refused")
}

// checkDestroyLeftIt is the destroy's half of name reuse: the destroy
// completes, drops the resource with the "another cluster now" warning, and
// sends no DELETE, so a plain pipeline's teardown can finish without deleting the
// other tool's cluster.
func (p *formalProxy) checkDestroyLeftIt(t *testing.T, result applied) {
	t.Helper()
	p.mu.Lock()
	deletes := p.calmDeletes
	p.mu.Unlock()
	text := protoDiagText(result.diags)
	if errs := diagnosticErrors(result.diags); len(errs) != 0 || !result.state.IsNull() {
		t.Fatalf("the plain destroy after the name was reused didn't complete: %s", text)
	}
	if !strings.Contains(text, "is another cluster now") || deletes != 0 {
		t.Fatalf("the plain destroy after the name was reused sent %d DELETEs or lacked the warning: %s", deletes, text)
	}
}
