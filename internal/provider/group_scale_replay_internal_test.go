package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/fakeserver"
)

// scalePoint is one state of formal/PoolScale.tla, as
// formal/generate_test.go writes it, with the action that reached it.
type scalePoint struct {
	Action, Phase, Intent string
	Recovery, Managed     bool
	LostOwnership         bool
	Remote                struct {
		State                              string
		UID, CPU, GPU, Admissions, Deletes int
	}
	Scenario struct {
		Kind                       string
		CPU, GPU, WantCPU, WantGPU int
		Managed, Exists, Affected  bool
	}
}

type scaleCase struct {
	Model, Family, Name string
	Trace               []scalePoint
}

// scaleApply is one Terraform apply of a generated trace. A model run ends at
// Reapply, and also where the provider ends the apply itself: a scale or a
// create whose answer is lost fails the apply, which the model folds into
// one run. A lost DELETE doesn't: with the UID held, it's read back first.
type scaleApply struct {
	writes      []string
	env         []scaleEnv
	interruptAt string
	stopAfter   int
	interrupted bool
	keptCreate  bool
	commitLost  bool
	skipped     bool
	stops       bool
	end         scalePoint
	remoteAt    scalePoint
	afterwards  []scaleEnv
}

type scaleEnv struct {
	phase         string
	after         int
	before, point scalePoint
}

var scaleClientSteps = map[string]bool{"Plan": true, "Dispatch": true, "Observe": true, "Commit": true}

func (c scaleCase) applies(t *testing.T) []scaleApply {
	t.Helper()
	applies := []scaleApply{{}}
	for i, point := range c.Trace[1:] {
		before := c.Trace[i]
		a := &applies[len(applies)-1]
		if point.Action == "Reapply" {
			applies = append(applies, scaleApply{})
			continue
		}
		later := len(a.afterwards)
		if !a.project(before, point) {
			t.Fatalf("no protocol projection for %s", point.Action)
		}
		if len(a.afterwards) == later {
			a.end = point
		}
		if len(a.afterwards) == 0 {
			a.remoteAt = point
		}
		if point.Action == "LoseAnswer" && (before.Intent == "scale" || before.Intent == "create") {
			a.stops = true
			applies = append(applies, scaleApply{})
		}
	}
	return slices.DeleteFunc(applies, func(a scaleApply) bool { return a.end.Action == "" && len(a.afterwards) == 0 })
}

func (a *scaleApply) project(before, point scalePoint) bool {
	switch {
	case point.Action == "KeepInterruptedReplacement":
		a.keptCreate = true
		a.interrupt(before)
	case point.Action == "Interrupt":
		a.interrupt(before)
	case point.Action == "Answer":
		a.writes = append(a.writes, "answer")
		a.stops = a.stops || point.Phase == "refused"
	case point.Action == "LoseAnswer" && point.Remote.Admissions > before.Remote.Admissions:
		a.writes = append(a.writes, "lose-admitted")
	case point.Action == "LoseAnswer":
		a.writes = append(a.writes, "lose-refused")
	case point.Action == "Plan" && point.Phase == "refused":
		a.stops = true
	case scaleClientSteps[point.Action]:
	case a.interrupted || slices.Contains([]string{"stopped", "commit", "done", "refused"}, before.Phase):
		a.afterwards = append(a.afterwards, scaleEnv{phase: before.Phase, before: before, point: point})
	case slices.Contains([]string{"DeliverLate", "FinishOperation", "FinishDelete"}, point.Action):
		a.env = append(a.env, scaleEnv{phase: before.Phase, after: len(a.writes), before: before, point: point})
	default:
		return false
	}
	return true
}

func (a *scaleApply) interrupt(before scalePoint) {
	a.interrupted = true
	a.stopAfter = len(a.writes)
	switch {
	case before.Phase == "wire":
		a.writes = append(a.writes, "hold")
	case before.Phase == "commit":
		a.commitLost = true
	case before.Phase == "plan" && len(a.writes) == 0:
		a.skipped = true
	default:
		a.interruptAt = before.Phase
	}
}

func TestGroupScaleModelReplay(t *testing.T) {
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
		Cases []scaleCase
	}
	if err = json.Unmarshal(data, &input); err != nil {
		t.Fatalf("read lifecycle replay: %v", err)
	}
	fake := startLifecycleFake(t)
	families := strings.Fields(os.Getenv("FORMAL_SCALE_FAMILIES"))
	ran := 0
	for _, c := range input.Cases {
		if c.Model != "scale" || (len(families) > 0 && !slices.Contains(families, c.Family)) {
			continue
		}
		ran++
		t.Run(c.Name, func(t *testing.T) {
			if !slices.Contains(replayedScaleFamilies, c.Family) {
				t.Fatalf("no replay for the %s family", c.Family)
			}
			var actions []string
			for _, p := range c.Trace {
				actions = append(actions, p.Action+"/"+p.Intent)
			}
			t.Logf("seed %d, %s: %s", input.Seed, c.Name, strings.Join(actions, " "))
			newScaleReplay(t, fake, c).run(t)
		})
	}
	if ran == 0 {
		t.Fatal("no scale cases in the replay input")
	}
}

var replayedScaleFamilies = []string{"group-missing-pool", "group-add-and-grow", "group-drop-and-grow", "group-from-zero-refused",
	"group-add-replacement", "group-mixed-replacement", "cluster-to-zero", "cluster-mixed-grow", "cluster-mixed-guard"}

// scaleReplay drives one generated case against an instance group.
type scaleReplay struct {
	c                      scaleCase
	id                     string
	collection             string
	fake                   *fakeserver.Fake
	sender                 *formalProxy
	url                    string
	current                applied
	answeredReplacementUID string

	mu          sync.Mutex
	held        []formalRequest
	admissions  int
	apply       *scaleApply
	interrupt   context.CancelFunc
	writeIndex  int
	pending     []scaleEnv
	wrote       bool
	applying    bool
	conflicted  bool
	reads       int
	heldRead    *formalReply
	interrupted bool
	err         error
	calls       []string
}

func newScaleReplay(t *testing.T, fake *fakeserver.Fake, c scaleCase) *scaleReplay {
	t.Helper()
	r := &scaleReplay{c: c, fake: fake, id: replayID("fs", c.Name), collection: formalGroupCollection}
	if c.Trace[0].Scenario.Kind == "cluster" {
		r.collection = formalCollection
	}
	r.sender = &formalProxy{fake: fake, path: r.collection + "/" + r.id}
	proxy := httptest.NewServer(r)
	t.Cleanup(proxy.Close)
	r.url = proxy.URL
	return r
}

// groupRun configures the group, or the cluster, with the pools given. A
// negative size leaves the pool out of node_pool. A scenario on an affected
// API runs the provider against the release with the empty pool scale guard.
func (r *scaleReplay) groupRun(t *testing.T, cpu, gpu int) *protocolRun {
	t.Helper()
	env := map[string]string{
		EnvVar(envClientID):     r.fake.Secrets["FAKE_CLIENT_ID"],
		EnvVar(envClientSecret): r.fake.Secrets["FAKE_CLIENT_SECRET"],
	}
	if r.c.Trace[0].Scenario.Affected {
		env[EnvVar("API_VERSION")] = "1.3.1-rc.4"
	} else if r.collection == formalCollection {
		// An unset version also guards growth. This scenario requires a known unaffected API.
		env[EnvVar("API_VERSION")] = "1.4.0-dev.10"
	}
	p := &aiProvider{version: "test", lookupEnv: envMap(saEnv(env))}
	values := map[string]tftypes.Value{
		"id": str(r.id), "project": str(formalProject), "region": str(formalRegion),
		"cluster_type": str("/v1/regions/" + formalRegion + "/compute/cluster-types/mixed-cpu-gpu"),
		"display_name": str("fake-deletes-slowly fake-creates-slowly"),
		nameNodePool:   r.pools(t, cpu, gpu),
	}
	if r.collection == formalCollection {
		return newProtocolRunWithProvider(t, r.url, clusterResourceSuffix, values, nil, p)
	}
	values["allow_replace"] = tftypes.NewValue(tftypes.Bool, true)
	return newProtocolRunWithProvider(t, r.url, instanceGroupResourceSuffix, values, nil, p)
}

// The fake defines gpu-workers even at zero. Use a distinct ID when the
// scenario requests a pool the cluster type does not define.
func (r *scaleReplay) gpuPool() string {
	if r.c.Family == "group-missing-pool" {
		return "missing-gpu-workers"
	}
	return "gpu-workers"
}

func (r *scaleReplay) pools(t *testing.T, cpu, gpu int) tftypes.Value {
	t.Helper()
	sizes := map[string]attr.Value{"cpu-workers": types.Int64Value(int64(cpu))}
	if gpu >= 0 {
		sizes[r.gpuPool()] = types.Int64Value(int64(gpu))
	}
	m := poolMap(t, sizes)
	if r.collection == formalCollection {
		m = clusterPoolMap(t, sizes)
	}
	value, err := m.ToTerraformValue(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return value
}

func clusterPoolMap(t *testing.T, sizes map[string]attr.Value) types.Map {
	t.Helper()
	elems := map[string]attr.Value{}
	for id, size := range sizes {
		o, d := types.ObjectValue(clusterNodePoolObjectType().AttrTypes, map[string]attr.Value{
			nameNodeCount: size,
			"labels":      types.MapNull(types.StringType),
			"taints":      types.ListNull(nodeTaintObjectType()),

			nameEffectiveTaints: types.ListNull(nodeTaintObjectType()),
		})
		if d.HasError() {
			t.Fatal(d)
		}
		elems[id] = o
	}
	m, d := types.MapValue(clusterNodePoolObjectType(), elems)
	if d.HasError() {
		t.Fatal(d)
	}
	return m
}

func (r *scaleReplay) run(t *testing.T) {
	t.Helper()
	r.seed(t)
	s := r.c.Trace[0].Scenario
	var keptUID string
	for index, a := range r.c.applies(t) {
		r.runApply(t, &a, r.groupRun(t, s.WantCPU, s.WantGPU))
		if os.Getenv("FORMAL_SCALE_CALLS") != "" {
			t.Logf("apply %d calls: %s", index+1, strings.Join(r.calls, "; "))
		}
		if err := r.check(t, a); err != nil {
			t.Fatalf("apply %d: %v\ncalls: %s\ndiagnostics: %s", index+1, err, strings.Join(r.calls, "; "), protoDiagText(r.current.diags))
		}
		keptUID = r.followKeptReplacement(t, a, keptUID)
		for _, step := range a.afterwards {
			if err := r.platform(t.Context(), step); err != nil {
				t.Fatalf("after apply %d, %s: %v", index+1, step.point.Action, err)
			}
		}
	}
	if keptUID != "" {
		t.Fatalf("no subsequent apply finished the kept replacement UID %q", keptUID)
	}
	r.checkSettled(t)
	if os.Getenv("FORMAL_SCALE_CALLS") != "" {
		t.Logf("last apply calls: %s", strings.Join(r.calls, "; "))
	}
}

// followKeptReplacement checks the replacement UID an interrupted apply kept,
// and that the apply finishing it resumed that same UID. It returns the UID
// still waiting to be finished.
func (r *scaleReplay) followKeptReplacement(t *testing.T, a scaleApply, keptUID string) string {
	t.Helper()
	if a.keptCreate {
		keptUID = r.answeredReplacementUID
		checkInterruptedReplacement(t, r.current, keptUID)
	}
	if keptUID != "" && a.end.Phase == "done" {
		checkResumedReplacement(t, r.current, r.sender, keptUID)
		return ""
	}
	return keptUID
}

// seed creates the group at the scenario's counts, and drops the GPU pool
// from management when the scenario starts with it unmanaged.
func (r *scaleReplay) seed(t *testing.T) {
	t.Helper()
	s := r.c.Trace[0].Scenario
	gpu := s.GPU
	if !s.Exists {
		gpu = -1
	}
	run := r.groupRun(t, s.CPU, gpu)
	null := tftypes.NewValue(run.obj, nil)
	created := run.apply(t.Context(), null, run.plan(null, nil))
	if errs := diagnosticErrors(created.diags); len(errs) != 0 || created.state.IsNull() {
		t.Fatalf("seed instance group: %v", errs)
	}
	r.current = created
	if !s.Managed && s.Exists {
		sparse := r.groupRun(t, s.CPU, -1)
		dropped := sparse.apply(t.Context(), created.state, sparse.plan(created.state, created.private))
		if errs := diagnosticErrors(dropped.diags); len(errs) != 0 {
			t.Fatalf("drop the GPU pool from management: %v", errs)
		}
		r.current = dropped
	}
}

func (r *scaleReplay) runApply(t *testing.T, a *scaleApply, run *protocolRun) {
	t.Helper()
	if a.skipped {
		r.current = applied{state: r.current.state, private: r.current.private}
		r.mu.Lock()
		r.calls, r.err = nil, nil
		for _, step := range a.env {
			if err := r.platform(t.Context(), step); err != nil && r.err == nil {
				r.err = fmt.Errorf("%s in %s: %w", step.point.Action, step.phase, err)
			}
		}
		r.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r.mu.Lock()
	r.apply, r.interrupt, r.writeIndex, r.pending = a, cancel, 0, slices.Clone(a.env)
	r.wrote, r.reads, r.conflicted, r.interrupted, r.err, r.calls = false, 0, false, false, nil, nil
	r.applying, r.heldRead = false, nil
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		r.apply, r.interrupt = nil, nil
		r.mu.Unlock()
	}()
	prior := r.current
	refreshed, private := prior.state, prior.private
	if !refreshed.IsNull() {
		refreshed, private = run.read(prior.state, prior.private)
	}
	plan, errs := run.tryPlan(refreshed, private)
	if len(errs) != 0 {
		r.current = applied{state: refreshed, private: private, diags: errorDiags(errs)}
		return
	}
	var result applied
	r.mu.Lock()
	r.applying = true
	r.mu.Unlock()
	switch {
	case len(plan.replace) != 0:
		result = r.replace(ctx, run, refreshed, plan)
	case plan.state.Equal(refreshed):
		result = applied{state: refreshed, private: private}
	default:
		result = run.apply(ctx, refreshed, plan)
	}
	r.settleUnwritten(t, a)
	if a.commitLost {
		result = applied{state: refreshed, private: private, diags: result.diags}
	}
	r.current = result
}

// settleUnwritten handles an apply that sent no write. The model may observe
// the platform settle, or stop, in a phase where the provider makes no call.
// Those platform steps run once the apply returns, and the stop becomes one
// after the provider returned but before Terraform saved its state.
func (r *scaleReplay) settleUnwritten(t *testing.T, a *scaleApply) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.wrote {
		return
	}
	if a.interruptAt != "" && !r.interrupted && a.interruptAt != "send" {
		r.interrupted, a.interruptAt, a.commitLost = true, "", true
	}
	if err := r.runPending(t.Context(), []string{"observe", "plan", "commit"}); err != nil && r.err == nil {
		r.err = err
	}
}

// replace does what Terraform does for a planned replacement: delete the
// group, then plan and apply its create.
func (r *scaleReplay) replace(ctx context.Context, run *protocolRun, prior tftypes.Value, plan protoPlan) applied {
	null := tftypes.NewValue(run.obj, nil)
	deleted := run.apply(ctx, prior, protoPlan{state: null, private: plan.private})
	if len(diagnosticErrors(deleted.diags)) != 0 {
		return deleted
	}
	create, errs := run.tryPlan(null, nil)
	if len(errs) != 0 {
		return applied{state: null, diags: errorDiags(errs)}
	}
	return run.apply(ctx, null, create)
}

func errorDiags(errs []string) []*tfprotov6.Diagnostic {
	out := make([]*tfprotov6.Diagnostic, 0, len(errs))
	for _, e := range errs {
		out = append(out, &tfprotov6.Diagnostic{Severity: tfprotov6.DiagnosticSeverityError, Summary: e})
	}
	return out
}

func (r *scaleReplay) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	body, err := readRequestBody(req)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	call := formalRequest{req.Method, req.URL.RequestURI(), req.Header.Clone(), body}
	r.mu.Lock()
	defer r.mu.Unlock()
	onGroup := req.URL.Path == r.sender.path || strings.HasPrefix(req.URL.Path, r.sender.path+"/") ||
		(req.Method == http.MethodPost && req.URL.Path == r.collection)
	if r.apply == nil || !onGroup {
		r.relay(req.Context(), w, call)
		return
	}
	r.scripted(req.Context(), w, call)
}

func (r *scaleReplay) scripted(ctx context.Context, w http.ResponseWriter, call formalRequest) {
	if strings.HasSuffix(call.path, "/scale") && r.conflicted {
		r.resend(ctx, w, call)
		return
	}
	write := call.method != http.MethodGet
	phases := []string{"plan", "observe"}
	switch {
	case write:
		phases = []string{"plan", "send", "wire"}
	case r.wrote:
		phases = []string{"observe", "plan", "commit"}
	}
	r.calls = append(r.calls, fmt.Sprintf("%s %s %v after %d", call.method, strings.TrimPrefix(call.path, r.sender.path), phases, r.writeIndex))
	if err := r.runPending(ctx, phases); err != nil {
		r.fail(w, err)
		return
	}
	if r.applying && !r.interrupted && r.writeIndex == r.apply.stopAfter && r.apply.interruptAt != "" && !r.stepsDue() &&
		slices.Contains(phases, r.apply.interruptAt) && (write || r.apply.interruptAt != "send") {
		r.interrupted = true
		r.interrupt()
		dropConnection(w, &r.err)
		return
	}
	if !write {
		if call.path == r.sender.path {
			r.reads++
		}
		r.read(ctx, w, call)
		return
	}
	r.writeCall(ctx, w, call)
}

// unsettledReads is how many times the provider reads the group unsettled
// after its write before the platform settles it. The provider's own reads
// after a write are two without any wait (settledRead reads twice), so three
// tells a provider that waits from one that commits what it read.
const unsettledReads = 3

// maxHeldReads stops holding the group unsettled when the model's step never
// comes, so the run fails on the missing step instead of waiting forever.
const maxHeldReads = 20

// runPending takes the platform steps due before this call. A step the model
// takes while the provider observes waits for unsettledReads reads first.
func (r *scaleReplay) runPending(ctx context.Context, phases []string) error {
	for len(r.pending) > 0 && r.pending[0].after == r.writeIndex && slices.Contains(phases, r.pending[0].phase) &&
		(r.pending[0].point.Action != "FinishOperation" || r.pending[0].phase != "observe" || !r.wrote ||
			r.reads >= unsettledReads) {
		if err := r.platform(ctx, r.pending[0]); err != nil {
			return fmt.Errorf("%s in %s: %w", r.pending[0].point.Action, r.pending[0].phase, err)
		}
		r.pending = r.pending[1:]
	}
	return nil
}

func (r *scaleReplay) writeCall(ctx context.Context, w http.ResponseWriter, call formalRequest) {
	if r.writeIndex >= len(r.apply.writes) {
		r.fail(w, fmt.Errorf("provider sent write %d (%s), the model sends %d", r.writeIndex+1, call.method, len(r.apply.writes)))
		return
	}
	outcome := r.apply.writes[r.writeIndex]
	r.writeIndex++
	r.wrote, r.reads, r.heldRead = true, 0, nil
	switch outcome {
	case "hold":
		r.held = append(r.held, call)
		r.interrupted = true
		r.interrupt()
		dropConnection(w, &r.err)
		return
	case "lose-refused":
		w.WriteHeader(http.StatusGatewayTimeout)
		return
	}
	reply, err := r.forward(ctx, call)
	if err != nil {
		r.fail(w, err)
		return
	}
	r.conflicted = strings.HasSuffix(call.path, "/scale") && reply.status == http.StatusConflict
	if outcome == "lose-admitted" {
		if reply.status >= 300 {
			r.fail(w, fmt.Errorf("the model admits a write whose answer is lost, and the fake answered %d", reply.status))
			return
		}
		w.WriteHeader(http.StatusGatewayTimeout)
		return
	}
	if call.method == http.MethodPost && reply.status == http.StatusCreated && r.apply.keptCreate {
		var row formalRow
		if err := json.Unmarshal(reply.body, &row); err != nil {
			r.fail(w, err)
			return
		}
		r.answeredReplacementUID = row.UID
	}
	r.err = errors.Join(r.err, writeReply(w, reply))
}

// resend serves a scale the provider sends again within one model step:
// scaleOnce's retry of a scale refused because the group was busy. The model
// takes it as part of the step before, so it is no write of its own and comes
// before any platform step. With the UID in state, as every replayed group
// holds it, a lost DELETE is read back, not resent, so a second is a write.
func (r *scaleReplay) resend(ctx context.Context, w http.ResponseWriter, call formalRequest) {
	r.calls = append(r.calls, call.method+" resent")
	reply, err := r.forward(ctx, call)
	if err != nil {
		r.fail(w, err)
		return
	}
	r.conflicted = strings.HasSuffix(call.path, "/scale") && reply.status == http.StatusConflict
	r.err = errors.Join(r.err, writeReply(w, reply))
}

func (r *scaleReplay) forward(ctx context.Context, call formalRequest) (formalReply, error) {
	reply, err := r.sender.send(ctx, call)
	r.noteStatus(reply.status)
	if err == nil && reply.status < 300 {
		r.admissions++
	}
	return reply, err
}

// read repeats the fake's in-flight observation until FinishOperation.
// A repeated observation leaves the execution, revision and pool counts
// together and avoids advancing the fake before the model settles.
func (r *scaleReplay) read(ctx context.Context, w http.ResponseWriter, call formalRequest) {
	state, due := r.settleDue()
	hold := call.path == r.sender.path && r.wrote && due && r.reads <= maxHeldReads
	if hold && r.heldRead != nil {
		r.noteStatus(r.heldRead.status)
		r.err = errors.Join(r.err, writeReply(w, *r.heldRead))
		return
	}
	reply, err := r.sender.send(ctx, call)
	r.noteStatus(reply.status)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	if hold && reply.status == http.StatusOK {
		var body struct{ State string }
		if err := json.Unmarshal(reply.body, &body); err != nil {
			r.fail(w, err)
			return
		}
		if body.State != state {
			r.fail(w, fmt.Errorf("the fake reports %q before FinishOperation, the model expects %q", body.State, state))
			return
		}
		r.heldRead = &reply
	}
	r.err = errors.Join(r.err, writeReply(w, reply))
}

// settleDue reports the model's FinishOperation still due in this observe,
// and the state the group holds until then.
func (r *scaleReplay) settleDue() (string, bool) {
	for _, step := range r.pending {
		if step.after == r.writeIndex && step.phase == "observe" && step.point.Action == "FinishOperation" {
			if step.before.Remote.State == "creating" {
				return "creating", true
			}
			return "updating", true
		}
	}
	return "", false
}

func (r *scaleReplay) relay(ctx context.Context, w http.ResponseWriter, call formalRequest) {
	reply, err := r.sender.send(ctx, call)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	r.err = errors.Join(r.err, writeReply(w, reply))
}

func (r *scaleReplay) fail(w http.ResponseWriter, err error) {
	if r.err == nil {
		r.err = err
	}
	http.Error(w, err.Error(), http.StatusInternalServerError)
}

// platform takes one model environment step on the fake. A late write the
// model doesn't admit expires unanswered.
func (r *scaleReplay) platform(ctx context.Context, step scaleEnv) error {
	point := step.point
	if point.Action != "DeliverLate" {
		return r.awaitGroup(ctx, point)
	}
	if len(r.held) == 0 {
		return fmt.Errorf("the model delivers a write the proxy never held")
	}
	call := r.held[0]
	r.held = r.held[1:]
	admitted := point.Remote.Admissions > step.before.Remote.Admissions
	if !admitted {
		return nil
	}
	reply, err := r.forward(ctx, call)
	if err == nil && (reply.status < 300) != admitted {
		err = fmt.Errorf("late %s answered %d, the model admits it: %v", call.method, reply.status, admitted)
	}
	return err
}

type groupRow struct {
	UID, State string
	NodePools  []struct {
		NodePool, ClusterTypeNodePoolID string
		DesiredCount, NodeCount         int
	}
}

func (r *scaleReplay) inspect(ctx context.Context) (groupRow, bool, error) {
	reply, err := r.sender.send(ctx, formalRequest{http.MethodGet, "/_harness/store" + r.sender.path, r.sender.ownerHeader(), nil})
	if err != nil || reply.status == http.StatusNotFound {
		return groupRow{}, false, err
	}
	var row groupRow
	return row, true, json.Unmarshal(reply.body, &row)
}

func (row groupRow) count(pool string) int {
	for _, p := range row.NodePools {
		if p.NodePool == pool || p.ClusterTypeNodePoolID == pool {
			return p.DesiredCount + p.NodeCount
		}
	}
	return 0
}

// remoteOf describes the fake's group as the model's remote state does.
func (r *scaleReplay) remoteOf(ctx context.Context) (string, error) {
	row, found, err := r.inspect(ctx)
	if err != nil || !found {
		return "absent", err
	}
	state := row.State
	if state == "updating" {
		state = "scaling"
	}
	return fmt.Sprintf("%s %d/%d", state, row.count("cpu-workers"), row.count(r.gpuPool())), nil
}

func modelRemote(p scalePoint) string {
	if p.Remote.State == "absent" {
		return "absent"
	}
	return fmt.Sprintf("%s %d/%d", p.Remote.State, p.Remote.CPU, p.Remote.GPU)
}

// awaitGroup reads the group until the fake shows the model's state.
func (r *scaleReplay) awaitGroup(ctx context.Context, point scalePoint) error {
	var last string
	for range 100 {
		got, err := r.remoteOf(ctx)
		if err != nil {
			return err
		}
		if last = got; got == modelRemote(point) {
			return nil
		}
	}
	return fmt.Errorf("the fake stayed %q, the model wants %q", last, modelRemote(point))
}

// interruptStops reports an interrupt that ends the apply with an error. An
// interrupt that keeps the replacement create, loses the commit or comes
// before the plan's first write leaves the apply without one.
func (a scaleApply) interruptStops() bool {
	return a.interrupted && !a.keptCreate && !a.commitLost && !a.skipped
}

func (r *scaleReplay) checkApply(a scaleApply) error {
	errs := diagnosticErrors(r.current.diags)
	stops := a.stops || a.interruptStops()
	switch {
	case r.err != nil:
		return r.err
	case !a.skipped && r.writeIndex != len(a.writes):
		return fmt.Errorf("provider sent %d writes, the model sends %d", r.writeIndex, len(a.writes))
	case !a.skipped && len(r.pending) != 0:
		return fmt.Errorf("provider never reached the model's %s in %s", r.pending[0].point.Action, r.pending[0].phase)
	case a.interruptAt != "" && !r.interrupted:
		return fmt.Errorf("provider never reached the interruption in %s", a.interruptAt)
	case !a.skipped && !r.c.Trace[0].Scenario.Exists && (len(errs) != 1 || !strings.Contains(errs[0], fmt.Sprintf("has no pool %q", r.gpuPool()))):
		return fmt.Errorf("missing pool refusal expected, got %v", errs)
	case stops && len(errs) == 0:
		return fmt.Errorf("the model stops this apply, and the provider ended it without an error")
	case !stops && len(errs) != 0:
		return fmt.Errorf("the model ends %s, and the provider failed: %v", a.end.Phase, errs)
	case r.admissions != a.remoteAt.Remote.Admissions:
		return fmt.Errorf("the fake admitted %d writes, the model %d", r.admissions, a.remoteAt.Remote.Admissions)
	}
	return nil
}

func (r *scaleReplay) check(t *testing.T, a scaleApply) error {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.checkApply(a); err != nil {
		return err
	}
	if a.end.Phase == "done" {
		if err := r.checkProjection(t, a.end); err != nil {
			return err
		}
	}
	if !slices.Contains([]string{"active", "absent"}, a.remoteAt.Remote.State) {
		return nil
	}
	got, err := r.remoteOf(t.Context())
	if err == nil && got != modelRemote(a.remoteAt) {
		err = fmt.Errorf("the fake holds %s, the model %s", got, modelRemote(a.remoteAt))
	}
	return err
}

// checkProjection holds a finished apply to ProjectionMatches: state names the
// GPU pool exactly when the model manages it.
func (r *scaleReplay) checkProjection(t *testing.T, end scalePoint) error {
	t.Helper()
	var attrs map[string]tftypes.Value
	if err := r.current.state.As(&attrs); err != nil {
		return err
	}
	var pools map[string]tftypes.Value
	if err := attrs[nameNodePool].As(&pools); err != nil {
		return err
	}
	if _, managed := pools[r.gpuPool()]; managed != end.Managed {
		return fmt.Errorf("state manages the GPU pool %v, the model %v", managed, end.Managed)
	}
	return nil
}

// checkSettled holds the case to NextApplyConverges or NextApplySettles.
func (r *scaleReplay) checkSettled(t *testing.T) {
	t.Helper()
	last := r.c.Trace[len(r.c.Trace)-1]
	if last.Phase != "done" && last.Phase != "refused" {
		t.Fatalf("the trace ends in %s", last.Phase)
	}
	got, err := r.remoteOf(t.Context())
	if err != nil || got != modelRemote(last) {
		t.Fatalf("after the last apply the fake holds %s, the model %s: %v", got, modelRemote(last), err)
	}
}

// stepsDue reports platform steps the model takes before the interruption
// that are still waiting for their call.
func (r *scaleReplay) stepsDue() bool {
	return len(r.pending) > 0 && r.pending[0].after == r.writeIndex
}

func (r *scaleReplay) noteStatus(status int) {
	if len(r.calls) > 0 {
		r.calls[len(r.calls)-1] += fmt.Sprintf(" -> %d", status)
	}
}
