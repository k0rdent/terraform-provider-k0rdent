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
	formalFirstPools = 2 // ClusterCreate.FirstPools
)

type formalPoint struct {
	Action, Phase                  string
	Held, Outstanding, ReadbackUID int
	Plan                           struct {
		Pools    int
		FollowUp string
	}
	Remote formalRemote
}

type formalRemote struct {
	State string
	UID   int
	Tag   bool
	Pools int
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
	posts                    []formalPost
	beforeRead               map[int][]formalPoint
	between                  []formalPoint
	requests                 []formalExchange
	end                      formalPoint
	interruption             string
	interruptAfterPosts      int
	provisional              bool
	readbackFault            int
	destroyTainted, reusedID bool
	replaceFailed            bool // the apply starts with the plan and the delete of a failed cluster
	repaired                 bool // somebody brings that cluster back between the two
	claim                    bool // a lookup takes the object, so the apply may change its metadata
	reads                    int  // reads up to the lookup that found the cluster
	scales                   int  // scales the apply sends
	scaleReadFault           bool // the read right before the scale shows another UID
	stop                     *formalStop
}

// formalStop records the phase when the model interrupts a takeover and
// whether a pending resize request reached the platform.
type formalStop struct {
	phase  string
	landed bool
}

// stages projects model actions onto provider HTTP calls and environment
// actions. Polls that repeat a model state are observed but do not move it.
func (c formalCase) stages(t *testing.T) []formalStage {
	t.Helper()
	stages := []formalStage{newFormalStage()}
	stages[0].end = c.Trace[0]
	for i, point := range c.Trace[1:] {
		before := c.Trace[i]
		stage := &stages[len(stages)-1]
		switch point.Action {
		case "Reapply", "ReapplyRejectedReadback", "ReapplyTakeover", "ReapplyOvertaken":
			next := newFormalStage()
			next.reusedID = point.Action == "ReapplyOvertaken" && point.Remote.UID == 0
			stages = append(stages, next)
			continue
		case "PlanReplacement":
			next := newFormalStage()
			next.replaceFailed, next.end = true, point
			stages = append(stages, next)
			continue
		case "RepairFailed":
			stage.repaired = true
			continue
		}
		if point.Action == "DestroyTainted" {
			next := newFormalStage()
			next.destroyTainted, next.reusedID = true, before.Remote.UID == 0
			next.end = point
			stages = append(stages, next)
			continue
		}
		if point.Action == "ReuseTaintedID" {
			// The ID changes between apply and replacement, or between the plan
			// of a replacement and its delete.
			stage.reusedID = stage.replaceFailed
			continue
		}
		stage.end = point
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
		// A resend's ownership gate confirms absence after the model's Lookup
		// and before Send. The first POST has no gate read.
		if len(s.posts) > 0 {
			s.requests = append(s.requests, formalExchange{method: http.MethodGet, status: http.StatusNotFound})
		}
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
	case "LookupFirst", "Lookup":
		status := http.StatusOK
		if before.Remote.State == "absent" {
			status = http.StatusNotFound
		}
		s.requests = append(s.requests, formalExchange{method: http.MethodGet, status: status})
		s.claim = s.claim || point.Phase == "waiting"
		s.reads = 0
		for _, request := range s.requests {
			if request.method == http.MethodGet {
				s.reads++
			}
		}
	case "CheckScale":
		s.scaleReadFault = point.ReadbackUID == 3 // ClusterCreate.OtherUID
	case "SendScale":
		s.scales++
	case "StopTakeover":
		s.interruption = point.Action
		s.interruptAfterPosts = len(s.posts)
		s.stop = &formalStop{phase: before.Phase, landed: before.Phase == "scale-wire" && point.Remote.State == "updating"}
		if before.Phase == "scale-wire" {
			s.scales++
		}
	case "ReadbackIdentity":
		switch point.ReadbackUID {
		case 3: // ClusterCreate.OtherUID
			s.readbackFault = http.StatusOK
		case 4: // ClusterCreate.Gone
			s.readbackFault = http.StatusNotFound
		case 5: // ClusterCreate.Forbidden
			s.readbackFault = http.StatusForbidden
		}
	case "ObserveReady", "ConfirmReady", "RejectReadback", "RecordFailure", "ReplaceFailed", "BeginScale", "FinishScale":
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
	case "stopped", "takeover-stopped":
		s.between = append(s.between, point)
	default:
		s.beforeRead[len(s.posts)] = append(s.beforeRead[len(s.posts)], point)
	}
}

func (s *formalStage) platformStep(before, point formalPoint) {
	if before.Phase == "stopped" || before.Phase == "takeover-stopped" {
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
	NodePools               []struct {
		ID        string
		NodeCount int
	}
}

func (r formalRow) workers() int {
	for _, pool := range r.NodePools {
		if pool.ID == "gpu-workers" {
			return pool.NodeCount
		}
	}
	return 0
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
	mu                  sync.Mutex
	fake                *fakeserver.Fake
	path                string
	pending             []formalRequest
	admittedAuth        string
	admissions          []formalRow
	exchanges           []formalExchange
	current             *formalStage
	interrupt           context.CancelFunc
	postIndex           int
	exchangeStart       int
	interrupted         bool
	servedReadbackFault bool
	patched             bool // the stage's claim sent its metadata PATCH
	reads               int  // reads of the cluster in this stage
	scales              int  // scales sent in this stage
	settledReads        int  // reads since the apply first saw the cluster active, or active again after its scale
	servedScaleFault    bool
	reuser              applied // another actor's cluster that took the ID before a replacement's delete
	calm                bool    // pass every call through, for the next plain apply
	calmDeletes         int     // DELETEs on the cluster sent while calm
	err                 error
	plant               bool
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
	case req.Method == http.MethodPost && req.URL.Path == p.path+"/scale" && p.current != nil:
		return p.scriptedScale(req.Context(), sent)
	case req.Method == http.MethodPatch && req.URL.Path == p.path && p.current != nil && p.current.claim:
		return p.claimChange(req.Context(), sent)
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

// scriptedScale forwards a takeover's scale, or stops the run while it's on the wire.
func (p *formalProxy) scriptedScale(ctx context.Context, sent formalRequest) (formalReply, bool, error) {
	if p.scales >= p.current.scales || p.interrupted {
		return formalReply{}, false, fmt.Errorf("provider sent a scale the model doesn't send: %s", sent.body)
	}
	p.scales++
	p.settledReads = 0
	stop := p.current.stop
	onWire := stop != nil && stop.phase == "scale-wire"
	if onWire {
		p.interrupted = true
		p.interrupt()
		// The run's context ends the request. The platform still gets it.
		ctx = context.WithoutCancel(ctx)
	}
	if onWire && !stop.landed {
		p.exchanges = append(p.exchanges, formalExchange{method: http.MethodPost, stage: "scale"})
		return formalReply{}, true, nil
	}
	reply, err := p.send(ctx, sent)
	p.exchanges = append(p.exchanges, formalExchange{method: http.MethodPost, stage: "scale", status: reply.status})
	if err == nil && reply.status != http.StatusOK {
		err = fmt.Errorf("the scale answered %d: %s", reply.status, reply.body)
	}
	return reply, onWire, err
}

// stopsHere reports the read at which the model interrupts a takeover. After the
// lookup that found the cluster, the apply reads it to compare its fixed
// settings, waits until it's active, reads it back, and reads it once more
// before a scale.
func (p *formalProxy) stopsHere() bool {
	afterLookup := p.reads - p.current.reads
	switch p.current.stop.phase {
	case "waiting":
		return afterLookup == 2
	case "readback":
		return p.settledReads == 1
	case "scale":
		return p.settledReads == 2
	case "scaling":
		return p.scales > 0
	default:
		return false
	}
}

// countRead notes a read that the platform answered.
func (p *formalProxy) countRead(status int) {
	row := p.exchanges[len(p.exchanges)-1].row
	switch {
	case p.settledReads > 0:
		p.settledReads++
	case status == http.StatusOK && row.State == "active" && (!p.current.claim || p.reads-p.current.reads >= 2):
		p.settledReads = 1
	}
}

// claimChange forwards the only write a claim can send, a metadata PATCH. The
// model omits metadata, so the PATCH must preserve all modelled values. Any
// display name or description must match the current value, and the tags must
// retain the configuration's create token. Each stage sends at most one PATCH.
func (p *formalProxy) claimChange(ctx context.Context, sent formalRequest) (formalReply, bool, error) {
	var body, held map[string]json.RawMessage
	if err := json.Unmarshal(sent.body, &body); err != nil {
		return formalReply{}, false, err
	}
	stored, err := p.send(ctx, formalRequest{http.MethodGet, "/_harness/store" + p.path, p.ownerHeader(), nil})
	if err == nil {
		err = json.Unmarshal(stored.body, &held)
	}
	if err != nil {
		return formalReply{}, false, err
	}
	for key, value := range body {
		if key != "tags" && (key != "displayName" && key != "description" || !bytes.Equal(value, held[key])) {
			return formalReply{}, false, fmt.Errorf("claim PATCH changed %s: %s", key, sent.body)
		}
	}
	var tags map[string]string
	if err = json.Unmarshal(body["tags"], &tags); err != nil || tags[createTokenTag()] != formalToken {
		return formalReply{}, false, fmt.Errorf("claim PATCH dropped the create token: %s", sent.body)
	}
	if p.patched {
		return formalReply{}, false, fmt.Errorf("claim sent two metadata changes")
	}
	p.patched = true
	reply, err := p.forward(ctx, sent, "claim")
	return reply, false, err
}

func (p *formalProxy) poll(ctx context.Context, sent formalRequest) (formalReply, bool, error) {
	for _, point := range p.current.beforeRead[p.postIndex] {
		if err := p.platform(ctx, point); err != nil {
			return formalReply{}, false, err
		}
	}
	delete(p.current.beforeRead, p.postIndex)
	p.reads++
	stops := p.current.interruption != "" && p.postIndex == p.current.interruptAfterPosts
	if stops && p.current.stop != nil {
		stops = p.stopsHere()
	}
	if !p.interrupted && stops {
		// The POST already returned the UID. Interrupt before the first
		// poll's response leaves the proxy, as the protocol controls do.
		p.interrupted = true
		p.interrupt()
		p.exchanges = append(p.exchanges, formalExchange{method: http.MethodGet, stage: "interrupted"})
		return formalReply{}, true, nil
	}
	reply, err := p.forward(ctx, sent, "poll")
	if err != nil {
		return reply, false, err
	}
	settled := p.settledReads
	p.countRead(reply.status)
	switch {
	case p.current.scaleReadFault && settled >= 2 && reply.status == http.StatusOK:
		p.servedScaleFault = true
		err = wrongReadbackUID(&reply)
	case p.current.readbackFault != 0 && reply.status == http.StatusOK && p.scales == p.current.scales:
		err = p.faultReadback(&reply, settled)
	}
	return reply, false, err
}

// faultReadback supplies the model's answer on the first read after the poll
// that observed readiness. It leaves the underlying fake row alone. After a
// scale several reads can follow that poll, so each of them gets the answer.
func (p *formalProxy) faultReadback(reply *formalReply, settled int) error {
	if settled == 0 || p.servedReadbackFault && p.scales == 0 {
		return nil
	}
	p.servedReadbackFault = true
	if p.current.readbackFault == http.StatusOK {
		return wrongReadbackUID(reply)
	}
	reply.status = p.current.readbackFault
	reply.body = fmt.Appendf(nil, "{\"error\":{\"code\":%d,\"message\":\"model final readback refusal\",\"requestId\":\"formal-replay\"}}", reply.status)
	reply.header.Set("Content-Length", fmt.Sprint(len(reply.body)))
	exchange := &p.exchanges[len(p.exchanges)-1]
	exchange.status, exchange.row = reply.status, formalRow{}
	return nil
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
	bin, err := providerFakeBin()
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
	newRun := func(pools int) func(string) *protocolRun {
		return formalClusterRun(t, endpoint, id, p, formalDisplay(c.Family), pools)
	}
	first, last := c.Trace[0].Plan.Pools, c.Trace[len(c.Trace)-1]
	token := formalToken
	if c.Trace[0].Plan.FollowUp == "tokenless" {
		token = ""
	}
	null := tftypes.NewValue(newRun(first)(token).obj, nil)
	var seed applied
	if c.Trace[0].Remote.State == "active" {
		foreign := newRun(first)(formalForeign)
		seed = foreign.apply(t.Context(), null, foreign.plan(null, nil))
		if errs := diagnosticErrors(seed.diags); len(errs) != 0 || protoStateOf(t, seed.state) != "active" {
			t.Fatalf("seed foreign cluster: %v", errs)
		}
	}
	current := c.replayStages(t, p, newRun, token, applied{state: null})
	if !p.reuser.state.IsNull() {
		seed = p.reuser
	}
	if end := last.Phase; token != "" && createStops[end] {
		// The fake keys lasting faults on the display name. The calm run
		// drops the fault marker to simulate the fault clearing.
		p.nextPlainApply(t, formalClusterRun(t, endpoint, id, p, formalDisplay(""), last.Plan.Pools), current, end, seed)
	}
}

func (c formalCase) replayStages(t *testing.T, p *formalProxy, newRun func(int) func(string) *protocolRun, token string, current applied) applied {
	t.Helper()
	for index, stage := range c.stages(t) {
		run := newRun(stage.end.Plan.Pools)(token)
		if stage.destroyTainted {
			current = p.replaceTainted(t, newRun(stage.end.Plan.Pools), run, current, stage.reusedID)
		}
		if stage.replaceFailed {
			current = p.replaceFailed(t, newRun(stage.end.Plan.Pools), run, current, stage)
		}
		if stage.end.Phase == "overtaken" {
			continue // The delete ended that apply.
		}
		current = p.runStage(t, run, current, stage)
		if err := p.checkStage(t, current, stage); err != nil {
			t.Fatalf("apply %d: %v\nprotocol:\n%sdiagnostics: %s", index+1, err, p.protocol(), protoDiagText(current.diags))
		}
	}
	return current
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
	case "takeover-scale-refused":
		display += " fake-scale-refused-unchanged"
	}
	return display
}

func formalClusterRun(t *testing.T, endpoint, id string, p *formalProxy, display string, workers int) func(token string) *protocolRun {
	t.Helper()
	return func(token string) *protocolRun {
		values := map[string]tftypes.Value{
			"id": str(id), "project": str(formalProject), "region": str(formalRegion),
			"cluster_type": str("/v1/regions/" + formalRegion + "/compute/cluster-types/gpu-training"),
			"display_name": str(display), onCreateTimeoutAttribute: str(createTimeoutKeeps),
		}
		if token != "" {
			values[createTokenAttribute] = str(token)
		}
		values[nameNodePool] = tftypes.NewValue(tftypes.Map{ElementType: clusterPoolTFType()}, map[string]tftypes.Value{
			"control-plane": clusterPoolTFValue(1),
			"gpu-workers":   clusterPoolTFValue(workers),
		})
		provider := &aiProvider{version: "test", lookupEnv: envMap(saEnv(map[string]string{
			EnvVar(envClientID): p.fake.Secrets["FAKE_CLIENT_ID"], EnvVar(envClientSecret): p.fake.Secrets["FAKE_CLIENT_SECRET"],
		}))}
		return newProtocolRunWithProvider(t, endpoint, clusterResourceSuffix, values, map[string]string{"create": "4s"}, provider)
	}
}

// Terraform plans a tainted row as a fresh create. The delete still gets
// the old state and its UID, but the plan drops the private failure record.
func destroyTainted(run *protocolRun, prior applied) applied {
	return run.destroy(prior.state, nil)
}

func TestTaintedReplacementDropsPrivateData(t *testing.T) {
	t.Parallel()
	server := &legacyServer{t: t}
	obj := tftypes.Object{AttributeTypes: map[string]tftypes.Type{"uid": tftypes.String}}
	state := tftypes.NewValue(obj, map[string]tftypes.Value{"uid": str("held")})
	run := &protocolRun{t: t, ps: server, typeName: ResourceName(clusterResourceSuffix), obj: obj, config: state}
	destroyTainted(run, applied{state: state, private: []byte("failed create")})
	req := server.applied
	if req == nil || !run.value(req.PriorState).Equal(state) || !run.value(req.PlannedState).IsNull() || len(req.PlannedPrivate) != 0 {
		t.Fatalf("want a delete with the held UID and no private data, got %+v", req)
	}
}

// In the name reuse trace a different actor takes the ID before the modeled destroy.
func (p *formalProxy) replaceTainted(t *testing.T, newRun func(string) *protocolRun, run *protocolRun, prior applied, reused bool) applied {
	t.Helper()
	p.mu.Lock()
	p.calm = true
	p.mu.Unlock()
	var foreignUID string
	if reused {
		foreignUID = valueUID(t, reuseID(t, newRun, run, prior).state)
	}
	p.mu.Lock()
	p.calmDeletes = 0
	p.mu.Unlock()
	gone := destroyTainted(run, prior)
	if !gone.state.IsNull() || len(diagnosticErrors(gone.diags)) != 0 {
		t.Fatalf("destroy-first replacement did not clear the row: %s", protoDiagText(gone.diags))
	}
	p.mu.Lock()
	deletes := p.calmDeletes
	p.calm = false
	p.mu.Unlock()
	wantDeletes := 1
	if reused {
		wantDeletes = 0
	}
	row, err := p.inspect(t.Context())
	if err != nil || deletes != wantDeletes || row.UID != foreignUID {
		t.Fatalf("replacement destroy sent %d DELETEs and left UID %q, want %d and %q: %v", deletes, row.UID, wantDeletes, foreignUID, err)
	}
	return gone
}

// reuseID has another actor remove the held cluster and take its ID.
func reuseID(t *testing.T, newRun func(string) *protocolRun, run *protocolRun, prior applied) applied {
	t.Helper()
	if gone := run.destroy(prior.state, prior.private); !gone.state.IsNull() || len(diagnosticErrors(gone.diags)) != 0 {
		t.Fatalf("the other actor could not remove the fixture: %s", protoDiagText(gone.diags))
	}
	foreign := newRun(formalForeign)
	null := tftypes.NewValue(foreign.obj, nil)
	seed := foreign.apply(t.Context(), null, foreign.plan(null, nil))
	if seed.state.IsNull() || len(diagnosticErrors(seed.diags)) != 0 {
		t.Fatalf("the other actor could not take the ID: %s", protoDiagText(seed.diags))
	}
	return seed
}

// replaceFailed runs refresh, planning, and the delete phase of apply after an
// untainted failed create. The plan calls for replacement. The provider sends
// the delete only if the cluster still has the same UID and remains failed.
func (p *formalProxy) replaceFailed(t *testing.T, newRun func(string) *protocolRun, run *protocolRun, prior applied, stage formalStage) applied {
	t.Helper()
	p.mu.Lock()
	p.calm = true
	p.mu.Unlock()
	held := valueUID(t, prior.state)
	state, private := run.read(prior.state, prior.private)
	plan := run.plan(state, private)
	if protoStateOf(t, state) != "failed" || len(plan.replace) == 0 {
		t.Fatalf("the refreshed failure record did not plan replacement, state %q", protoStateOf(t, state))
	}
	var want string
	switch {
	case stage.repaired:
		p.repair(t)
		want = held
	case stage.reusedID:
		p.reuser = reuseID(t, newRun, newRun(formalToken), applied{state: state, private: private})
		want = valueUID(t, p.reuser.state)
	}
	p.mu.Lock()
	p.calmDeletes = 0
	p.mu.Unlock()
	gone := run.destroy(state, plan.private)
	p.mu.Lock()
	deletes := p.calmDeletes
	p.calm = false
	p.mu.Unlock()
	wantDeletes := 1
	if stage.repaired || stage.reusedID {
		wantDeletes = 0
	}
	row, err := p.inspect(t.Context())
	if err != nil || deletes != wantDeletes || row.UID != want {
		t.Fatalf("the replacement of a failed cluster sent %d DELETEs and left UID %q, want %d and %q: %v", deletes, row.UID, wantDeletes, want, err)
	}
	errs := diagnosticErrors(gone.diags)
	if stage.end.Phase == "overtaken" {
		if len(errs) != 1 || !strings.Contains(errs[0], "the cluster changed since the plan") || gone.state.IsNull() || valueUID(t, gone.state) != held {
			t.Fatalf("the delete after the cluster changed should fail and keep its row, got %s", protoDiagText(gone.diags))
		}
		return applied{state: gone.state, private: private}
	}
	if !gone.state.IsNull() || len(errs) != 0 {
		t.Fatalf("the replacement of a failed cluster did not clear the row: %s", protoDiagText(gone.diags))
	}
	return gone
}

// repair sends an empty security group list and waits for the cluster to
// return to `active`.
func (p *formalProxy) repair(t *testing.T) {
	t.Helper()
	header := http.Header{"Authorization": {p.admittedAuth}, "Content-Type": {"application/json"}}
	reply, err := p.send(t.Context(), formalRequest{http.MethodPatch, p.path, header, []byte(`{"securityGroups":[]}`)})
	if err != nil || reply.status != http.StatusAccepted {
		t.Fatalf("the group change that repairs the cluster answered %d: %s %v", reply.status, reply.body, err)
	}
	if err := p.awaitPlatform(t.Context(), formalPoint{Remote: formalRemote{State: "active"}}); err != nil {
		t.Fatal(err)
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
	p.servedReadbackFault, p.servedScaleFault, p.patched = false, false, false
	p.reads, p.settledReads, p.scales = 0, 0, 0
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
	if len(stage.beforeRead) != 0 || stage.readbackFault != 0 && !p.servedReadbackFault || stage.scaleReadFault && !p.servedScaleFault {
		return fmt.Errorf("provider did not reach the scheduled read fault")
	}
	if p.scales != stage.scales {
		return fmt.Errorf("provider sent %d scales, model wanted %d", p.scales, stage.scales)
	}
	if stage.stop != nil && !p.interrupted {
		return fmt.Errorf("provider did not reach the scheduled stop in %s", stage.stop.phase)
	}
	if err := p.checkRequests(stage.requests); err != nil {
		return err
	}
	for _, point := range stage.between {
		if err := p.platform(t.Context(), point); err != nil {
			return err
		}
	}
	admissions := stage.end.Remote.UID
	if stage.reusedID {
		admissions = 1 // The original admission preceded the foreign fixture.
	}
	if len(p.admissions) != admissions {
		return fmt.Errorf("NoDuplicate/admission: fake admitted %d creates, model wanted %d", len(p.admissions), admissions)
	}
	if len(p.pending) != stage.end.Outstanding {
		return fmt.Errorf("proxy held %d requests, model wanted %d", len(p.pending), stage.end.Outstanding)
	}
	if !result.state.IsNull() != (stage.end.Held != 0) {
		return fmt.Errorf("state presence differs from the model's held UID %d", stage.end.Held)
	}
	if stage.end.Remote.UID == 1 && stage.end.Held == 0 && p.admissions[0].Tags[createTokenTag()] != formalToken {
		return fmt.Errorf("NoOrphan: admitted cluster has neither a held UID nor the durable tag")
	}
	return p.checkOutcome(t, result, stage)
}

func (p *formalProxy) checkRequests(wanted []formalExchange) error {
	for _, got := range p.exchanges[p.exchangeStart:] {
		if len(wanted) == 0 {
			break
		}
		if got.stage == "late" || got.stage == "expired" || got.stage == "cancel" || got.stage == "claim" || got.stage == "scale" {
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
	if err := checkTerminalDiagnostics(want, stage, result); err != nil {
		return err
	}
	if stage.end.Held != 0 {
		if err := p.checkHeld(t, result, stage.end); err != nil {
			return err
		}
	}
	if want == "stopped" {
		return nil
	}
	return p.checkPlatformOutcome(t, stage)
}

func checkTerminalDiagnostics(want string, stage formalStage, result applied) error {
	errs := diagnosticErrors(result.diags)
	switch want {
	case "takeover-stopped":
		if len(errs) == 0 {
			return fmt.Errorf("a stopped takeover should fail, got %s", protoDiagText(result.diags))
		}
	case "refused", "exhausted":
		if len(errs) == 0 {
			return fmt.Errorf("model ended %s but provider diagnostics succeeded", want)
		}
	case "readback-forbidden":
		text := protoDiagText(result.diags)
		if stage.end.Held == 0 {
			if len(errs) == 0 || !strings.Contains(text, "403 Forbidden") {
				return fmt.Errorf("a takeover whose final read got 403 should fail with it, got %s", text)
			}
			return nil
		}
		if len(errs) != 0 || !strings.Contains(text, "Could not confirm the cluster after create") || !strings.Contains(text, "403 Forbidden") {
			return fmt.Errorf("the final 403 should retain the row with its warning, got %s", text)
		}
	case "readback-gone", "identity-unconfirmed", "tainted":
		if want == "identity-unconfirmed" && (stage.scaleReadFault || stage.scales > 0) {
			// The check before the write must report the UID mismatch.
			if text := protoDiagText(result.diags); len(errs) == 0 || !strings.Contains(text, "UID") {
				return fmt.Errorf("a takeover that read another UID should fail with it, got %s", text)
			}
			return nil
		}
		return checkIdentityReadbackDiagnostic(want, errs)
	case "failed":
		// With `on_create_timeout = "keep"` the apply that sent the create warns. A
		// later apply over the failed cluster fails.
		wantErrs := 1
		if len(stage.posts) > 0 {
			wantErrs = 0
		}
		if len(errs) != wantErrs || !strings.Contains(protoDiagText(result.diags), "The platform failed the cluster create") {
			return fmt.Errorf("a failed create gave %d errors, want %d that name it: %s", len(errs), wantErrs, protoDiagText(result.diags))
		}
	case "done", "stopped":
		if len(errs) != 0 {
			return fmt.Errorf("model ended %s but provider rejected: %v", want, errs)
		}
	default:
		return fmt.Errorf("model ended at nonterminal phase %s", want)
	}
	return nil
}

func checkIdentityReadbackDiagnostic(phase string, errs []string) error {
	if len(errs) != 1 || !strings.Contains(errs[0], "Could not confirm the cluster's identity") {
		return fmt.Errorf("%s gave %v, want only the identity error", phase, errs)
	}
	if phase == "tainted" && !strings.Contains(errs[0], "terraform untaint") {
		return fmt.Errorf("the tainted row should report how to keep it, got %v", errs)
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
	if stage.claim && (row.UID != p.admissions[0].UID || row.Tags[createTokenTag()] != formalToken) {
		return fmt.Errorf("the takeover changed the cluster's UID or token")
	}
	if want == "takeover-stopped" && stage.scales == 0 && row.workers() != formalFirstPools {
		return fmt.Errorf("a takeover that sent no scale left %d workers", row.workers())
	}
	if want == "takeover-stopped" {
		return nil // A cluster still moving settles on the harness reads.
	}
	if want == "refused" && (row.UID == "" || row.Tags[createTokenTag()] != formalForeign) {
		return fmt.Errorf("foreign refusal did not preserve the foreign cluster")
	}
	if want == "done" && row.workers() != stage.end.Remote.Pools {
		return fmt.Errorf("the platform has %d workers, model wanted %d", row.workers(), stage.end.Remote.Pools)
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

func (p *formalProxy) checkHeld(t *testing.T, result applied, end formalPoint) error {
	t.Helper()
	phase := end.Phase
	uid := valueUID(t, result.state)
	if want := p.admissions[end.Held-1].UID; uid != want {
		return fmt.Errorf("Terraform held UID %q, expected admitted UID %q", uid, want)
	}
	if protocolPrivateUID(t, result.private) != uid {
		return fmt.Errorf("private state did not hold UID %q", uid)
	}
	if end.Plan.FollowUp != "tokenless" && end.Plan.FollowUp != "replacement" {
		if err := checkHeldCreateRecord(result.private, phase, uid); err != nil {
			return err
		}
	}
	switch phase {
	case "failed":
		// The failure is in the private record. Refresh projects it.
		return nil
	case "tainted", "readback-forbidden":
		if r3Marker(t, result.private) != (phase == "readback-forbidden") {
			return fmt.Errorf("unexpected unfinished-create marker for %s", phase)
		}
	}
	state := protoStateOf(t, result.state)
	wanted := map[string]string{"done": "active", "stopped": "creating"}[phase]
	if state != wanted {
		return fmt.Errorf("Terraform state %q, model phase %s wanted %q", state, phase, wanted)
	}
	return nil
}

func checkHeldCreateRecord(encoded []byte, phase, uid string) error {
	var private map[string][]byte
	if err := json.Unmarshal(encoded, &private); err != nil {
		return err
	}
	var record createRecord
	if err := json.Unmarshal(private[createRecordKey.name], &record); err != nil {
		return fmt.Errorf("read held create record: %w", err)
	}
	if record.UID != uid || !record.TokenSent {
		return fmt.Errorf("the create record did not hold the durable UID")
	}
	if phase == "failed" && !record.failed() {
		return fmt.Errorf("the retained record did not classify the failed create")
	}
	return nil
}

// createStops are the phases a create run can stop in that aren't the goal.
var createStops = map[string]bool{"refused": true, "exhausted": true, "failed": true, "identity-unconfirmed": true, "takeover-stopped": true}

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
	p.calm, p.current, p.calmDeletes = true, nil, 0
	p.mu.Unlock()
	prior, private := current.state, current.private
	if !prior.IsNull() {
		prior, private = run.read(prior, private)
	}
	result := plainApply(t, run, prior, private)
	errs := diagnosticErrors(result.diags)
	p.mu.Lock()
	deletes := p.calmDeletes
	p.mu.Unlock()
	if phase == "takeover-stopped" && (deletes != 0 || result.state.IsNull() || valueUID(t, result.state) != before.UID) {
		t.Fatalf("the apply after a stopped takeover sent %d DELETEs and didn't keep cluster %q: %s", deletes, before.UID, protoDiagText(result.diags))
	}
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
// reuse without adoption or deletion of the replacement cluster. A stop that
// left no row (RejectedReadbackOwnership's held = 0) is first claimed by the
// next plain apply, through the create token, with no manual step. Another
// tool's cluster then takes the ID. From the stop's state a plain apply
// refuses, and a plain destroy of a row the stop kept completes with a
// warning and sends no DELETE. Neither takes its UID into state or deletes
// it. Once it's gone, the next apply creates ours.
func (p *formalProxy) nameReuse(t *testing.T, newRun func(string) *protocolRun, stop applied) {
	t.Helper()
	p.mu.Lock()
	p.calm, p.current = true, nil
	p.mu.Unlock()
	ours := stop
	if stop.state.IsNull() {
		ours = p.claimAfterRejection(t, newRun(formalToken))
	}
	if gone := newRun(formalToken).destroy(ours.state, ours.private); len(diagnosticErrors(gone.diags)) != 0 {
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
	prior, private := stop.state, stop.private
	if !prior.IsNull() {
		prior, private = run.read(prior, private)
	}
	applyResult := plainApply(t, run, prior, private)
	p.checkLeftAlone(t, "plain apply", applyResult, theirs.UID, true)
	after := stop
	if !stop.state.IsNull() {
		p.mu.Lock()
		p.calmDeletes = 0
		p.mu.Unlock()
		after = newRun(formalToken).destroy(stop.state, stop.private)
		p.checkLeftAlone(t, "plain destroy", after, theirs.UID, false)
		p.checkDestroyLeftIt(t, after)
	}
	if gone := foreignRun.destroy(foreign.state, foreign.private); len(diagnosticErrors(gone.diags)) != 0 {
		t.Fatalf("the other tool removing its cluster: %s", protoDiagText(gone.diags))
	}
	again := newRun(formalToken)
	result := plainApply(t, again, after.state, after.private)
	if errs := diagnosticErrors(result.diags); len(errs) != 0 || result.state.IsNull() {
		t.Fatalf("after the other tool's cluster was removed, the next plain apply didn't reach the goal: %v", errs)
	}
	p.checkConverged(t, again, result, "identity-unconfirmed")
}

// claimAfterRejection is the next plain apply after a rejected readback left
// no row: the create token claims the admitted cluster, and state holds its
// UID with nothing left to change.
func (p *formalProxy) claimAfterRejection(t *testing.T, run *protocolRun) applied {
	t.Helper()
	null := tftypes.NewValue(run.obj, nil)
	claimed := plainApply(t, run, null, nil)
	if errs := diagnosticErrors(claimed.diags); len(errs) != 0 || claimed.state.IsNull() {
		t.Fatalf("after the rejected readback, the next plain apply didn't claim the cluster: %v\n%s", errs, protoDiagText(claimed.diags))
	}
	if uid := valueUID(t, claimed.state); uid != p.admissions[0].UID {
		t.Fatalf("the claim after the rejected readback holds UID %q, want the admitted %q", uid, p.admissions[0].UID)
	}
	p.checkConverged(t, run, claimed, "identity-unconfirmed")
	return claimed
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
