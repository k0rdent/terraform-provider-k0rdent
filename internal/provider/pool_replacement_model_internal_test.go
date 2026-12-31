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
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/fakeserver"
)

const formalGroupCollection = "/v1/regions/" + formalRegion + "/projects/" + formalProject + "/compute/instance-groups"

var providerFakeDir string

var providerFakeBin = sync.OnceValues(func() (fakeserver.Binary, error) {
	dir, err := os.MkdirTemp("", "k0rdent-provider-test-fake-")
	if err != nil {
		return fakeserver.Binary{}, err
	}
	providerFakeDir = dir
	return fakeserver.Build(dir, nil)
})

func TestMain(m *testing.M) {
	code := m.Run()
	if providerFakeDir != "" {
		if err := os.RemoveAll(providerFakeDir); err != nil {
			fmt.Fprintln(os.Stderr, "remove fake API test binary:", err)
			code = 1
		}
	}
	os.Exit(code)
}

func startLifecycleFake(t *testing.T) *fakeserver.Fake {
	t.Helper()
	return startLifecycleFakeWithCatalog(t, false)
}

func startLifecycleFakeWithVPCWaitTypes(t *testing.T) *fakeserver.Fake {
	t.Helper()
	return startLifecycleFakeWithCatalog(t, true)
}

func startLifecycleFakeWithCatalog(t *testing.T, vpcWaitTestTypes bool) *fakeserver.Fake {
	t.Helper()
	dir := t.TempDir()
	bin, err := providerFakeBin()
	if err != nil {
		t.Fatal(err)
	}
	fake, err := fakeserver.Start(fakeserver.Options{Bin: bin, SecretsFile: filepath.Join(dir, "creds"),
		URLFile: filepath.Join(dir, "url"), Log: io.Discard, Owned: true, VPCWaitTestTypes: vpcWaitTestTypes})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := fake.Kill(); err != nil {
			t.Error(err)
		}
	})
	return fake
}

func lifecycleGroupRun(t *testing.T, endpoint, id string, fake *fakeserver.Fake, cpu, gpu int64) *protocolRun {
	t.Helper()
	pool := poolMap(t, map[string]attr.Value{"cpu-workers": types.Int64Value(cpu), "gpu-workers": types.Int64Value(gpu)})
	value, err := pool.ToTerraformValue(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	p := &aiProvider{version: "test", lookupEnv: envMap(saEnv(map[string]string{
		EnvVar(envClientID):     fake.Secrets["FAKE_CLIENT_ID"],
		EnvVar(envClientSecret): fake.Secrets["FAKE_CLIENT_SECRET"],
	}))}
	values := map[string]tftypes.Value{
		"id": str(id), "project": str(formalProject), "region": str(formalRegion),
		"cluster_type":  str("/v1/regions/" + formalRegion + "/compute/cluster-types/mixed-cpu-gpu"),
		nameNodePool:    value,
		"allow_replace": tftypes.NewValue(tftypes.Bool, true),
	}
	return newProtocolRunWithProvider(t, endpoint, instanceGroupResourceSuffix, values, nil, p)
}

// late-admission holds the create until the runner stops, then delivers it.
// The last two use the same proxy and the same interruption, and differ from it
// only in when the create reaches the platform: before the runner stops.
// admitted-then-interrupted relays the 201 and stops the runner at its next
// request. admitted-reply-dropped stops the runner and drops the 201.
func TestInstanceGroupReplacementTimingReplay(t *testing.T) {
	if os.Getenv("FORMAL_REPLACEMENT_REPLAY") == "" {
		t.Skip("set FORMAL_REPLACEMENT_REPLAY=1 to exercise interrupted replacement")
	}
	fake := startLifecycleFake(t)
	for _, timing := range []string{"observed", "late-admission", "admitted-then-interrupted", "admitted-reply-dropped"} {
		t.Run(timing, func(t *testing.T) {
			c := replaceGroup(t, fake, timing)
			if timing == "observed" {
				c.observe(t)
				return
			}
			prior, private := c.interruptCreate(t)
			// Recovery gets only persisted state and the configuration. A fresh
			// runner cannot use any in-memory evidence from the earlier plan.
			c.replacement = lifecycleGroupRun(t, fake.URL, c.id, fake, 2, 0)
			c.recoverNext(t, prior, private)
		})
	}
}

// replacementCase is one group whose original was deleted for a replacement
// that hasn't been created yet.
type replacementCase struct {
	fake        *fakeserver.Fake
	id, timing  string
	sender      *formalProxy
	replacement *protocolRun
	null        tftypes.Value
	old         formalRow
}

func replaceGroup(t *testing.T, fake *fakeserver.Fake, timing string) *replacementCase {
	t.Helper()
	c := &replacementCase{fake: fake, id: "formal-group-" + timing, timing: timing}
	c.sender = &formalProxy{fake: fake, path: formalGroupCollection + "/" + c.id}
	original := lifecycleGroupRun(t, fake.URL, c.id, fake, 1, 1)
	c.null = tftypes.NewValue(original.obj, nil)
	created := original.apply(t.Context(), c.null, original.plan(c.null, nil))
	if errs := diagnosticErrors(created.diags); len(errs) != 0 || created.state.IsNull() {
		t.Fatalf("seed instance group: %v", errs)
	}
	var err error
	if c.old, err = c.sender.inspect(t.Context()); err != nil || c.old.UID == "" {
		t.Fatalf("read original instance group: %q, %v", c.old.UID, err)
	}
	c.replacement = lifecycleGroupRun(t, fake.URL, c.id, fake, 2, 0)
	change := c.replacement.plan(created.state, created.private)
	if len(change.replace) == 0 {
		t.Fatal("shrinking GPU while growing CPU must plan a replacement")
	}
	deleted := c.replacement.destroy(created.state, change.private)
	if errs := diagnosticErrors(deleted.diags); len(errs) != 0 || !deleted.state.IsNull() {
		t.Fatalf("delete before replacement: %v", errs)
	}
	return c
}

func (c *replacementCase) observe(t *testing.T) {
	t.Helper()
	finished := c.replacement.apply(t.Context(), c.null, c.replacement.plan(c.null, nil))
	row, err := c.sender.inspect(t.Context())
	if errs := diagnosticErrors(finished.diags); len(errs) != 0 || finished.state.IsNull() ||
		err != nil || row.UID == "" || row.UID == c.old.UID {
		t.Fatalf("observed replacement: UID %q, read error %v, diagnostics %v", row.UID, err, errs)
	}
}

// interruptCreate runs the replacement's create through a timedProxy and
// returns what the next apply starts from.
func (c *replacementCase) interruptCreate(t *testing.T) (tftypes.Value, []byte) {
	t.Helper()
	ctx, interrupt := context.WithCancel(t.Context())
	defer interrupt()
	timed := &timedProxy{t: t, sender: c.sender, timing: c.timing, interrupt: interrupt,
		queued: make(chan formalRequest, 1)}
	proxy := httptest.NewServer(timed)
	defer proxy.Close()
	interrupted := lifecycleGroupRun(t, proxy.URL, c.id, c.fake, 2, 0)
	lost := interrupted.apply(ctx, c.null, interrupted.plan(c.null, nil))
	if c.timing == "admitted-then-interrupted" {
		if !timed.answered.Load() {
			t.Fatal("the interrupted replacement never received a create answer")
		}
		checkInterruptedReplacement(t, lost, timed.answeredUID)
	} else {
		if len(diagnosticErrors(lost.diags)) == 0 {
			t.Fatalf("interruption without a create answer must return an error: %s", protoDiagText(lost.diags))
		}
		if !lost.state.IsNull() {
			t.Fatalf("%s: runner saved state without a create answer: %s", c.timing, protoDiagText(lost.diags))
		}
	}
	timed.deliverLate()
	if lost.state.IsNull() {
		return c.null, nil
	}
	return lost.state, lost.private
}

func (c *replacementCase) recoverNext(t *testing.T, prior tftypes.Value, private []byte) {
	t.Helper()
	row, err := c.sender.inspect(t.Context())
	if err != nil || row.UID == "" || row.UID == c.old.UID {
		t.Fatalf("the create did not leave a replacement with a new UID: %q, %v", row.UID, err)
	}
	planned, errs := c.replacement.tryPlan(prior, private)
	if len(errs) != 0 {
		t.Fatalf("planning recovery for replacement UID %q failed: %s", row.UID, strings.Join(errs, "\n"))
	}
	finished := c.replacement.apply(t.Context(), prior, planned)
	retained, err := c.sender.inspect(t.Context())
	if err != nil || retained.UID != row.UID {
		t.Fatalf("next apply changed the admitted replacement UID from %q to %q: %v", row.UID, retained.UID, err)
	}
	errs = diagnosticErrors(finished.diags)
	if replacementNeedsImport(c.id, finished.state.IsNull(), errs) {
		t.Fatalf("replacement requires import after a verified 409 conflict for UID %q: %s", row.UID, protoDiagText(finished.diags))
	}
	if len(errs) != 0 || finished.state.IsNull() {
		t.Fatalf("unexpected recovery result for replacement UID %q: %s", row.UID, protoDiagText(finished.diags))
	}
	checkResumedReplacement(t, finished, c.sender, row.UID)
}

func checkInterruptedReplacement(t *testing.T, result applied, uid string) {
	t.Helper()
	warned := false
	for _, d := range result.diags {
		if d.Severity == tfprotov6.DiagnosticSeverityWarning &&
			(d.Summary == "The instance group is still being created" ||
				d.Summary == "The instance group's final read was interrupted") &&
			strings.Contains(d.Detail, "untainted") {
			warned = true
		}
	}
	if !warned || len(diagnosticErrors(result.diags)) != 0 {
		t.Fatalf("expected the kept interruption warning without errors: %s", protoDiagText(result.diags))
	}
	if uid == "" || heldUIDOf(t, result) != uid || protocolPrivateUID(t, result.private) != uid || !r3Marker(t, result.private) {
		t.Fatalf("interrupted create did not retain its verified UID %q and unfinished marker", uid)
	}
}

func checkResumedReplacement(t *testing.T, result applied, sender *formalProxy, uid string) {
	t.Helper()
	if got := heldUIDOf(t, result); got != uid {
		t.Fatalf("recovery recorded UID %q, want %q", got, uid)
	}
	row, err := sender.inspect(t.Context())
	if err != nil || row.UID != uid || row.State != settledState {
		t.Fatalf("next apply did not finish UID %q: remote UID %q, state %q, read error %v", uid, row.UID, row.State, err)
	}
	if got := protoStateOf(t, result.state); got != settledState || r3Marker(t, result.private) {
		t.Fatalf("next apply recorded UID %q as %q, unsettled=%t, want %q and settled", uid, got, r3Marker(t, result.private), settledState)
	}
}

var replacementAttempt = regexp.MustCompile(`^Operation id: [A-Z2-7]{26} \(attempt 1\)$`)

func replacementNeedsImport(id string, empty bool, errs []string) bool {
	if !empty || len(errs) != 1 {
		return false
	}
	// The fake issues a fresh operation ID on each run. Check every
	// paragraph so a second failure cannot hide in the same diagnostic.
	parts := strings.Split(errs[0], "\n\n")
	if len(parts) != 8 || !replacementAttempt.MatchString(parts[6]) {
		return false
	}
	parts[6] = "Operation id: <operation> (attempt 1)"
	return strings.Join(parts, "\n\n") == replacementConflict(id)
}

func replacementConflict(id string) string {
	return fmt.Sprintf("An instance group named %[1]q already exists: The create for instance group %[1]q answered 409. "+
		"Reading it back found one this apply cannot show it created, since an instance group has no tags to carry a create token, "+
		"and its id was set in configuration, so it is not taken over. An earlier apply may have created it and been stopped before it saved state.\n\n"+
		"If another configuration or workspace manages it, choose another `id` for this one. If none does, import it, "+
		"replacing <address> with this resource's address, such as k0rdent_instance_group.example:\n\n"+
		"    terraform import '<address>' %[2]s/%[3]s/%[1]s\n\n"+
		"The platform answered 409 Conflict.\n\nan instance group named %[1]s already exists\n\n"+
		"Reason: ALREADY_EXISTS\n\nOperation id: <operation> (attempt 1)\n\nRequest id: fake-request-id", id, formalRegion, formalProject)
}

func TestReplacementImportEvidence(t *testing.T) {
	const id = "replacement"
	conflict := strings.Replace(replacementConflict(id), "<operation>", "ABCDEFGHIJKLMNOPQRSTUVWXYZ", 1)
	for _, tc := range []struct {
		name  string
		empty bool
		errs  []string
		want  bool
	}{
		{"conflict", true, []string{conflict}, true},
		{"plan error", true, []string{"next apply could not recover the replacement UID"}, false},
		{"forbidden", true, []string{strings.Replace(conflict, "409", "403", 1)}, false},
		{"timeout", true, []string{"request timed out"}, false},
		{"appended error", true, []string{conflict + "\nrequest timed out"}, false},
		{"embedded error", true, []string{strings.Replace(conflict, "Reason:", "timeout. Reason:", 1)}, false},
		{"second attempt", true, []string{strings.Replace(conflict, "attempt 1", "attempt 2", 1)}, false},
		{"second error", true, []string{conflict, "unexpected error"}, false},
		{"other group", true, []string{strings.ReplaceAll(conflict, id, "other")}, false},
		{"wrong import path", true, []string{strings.Replace(conflict, "/"+id, "/"+id+"-other", 1)}, false},
		{"missing refusal", true, []string{strings.Replace(conflict, "it is not taken over.", "", 1)}, false},
		{"state retained", false, []string{conflict}, false},
		{"empty result", true, nil, false},
		{"recovered", false, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := replacementNeedsImport(id, tc.empty, tc.errs); got != tc.want {
				t.Fatalf("recognized import conflict = %t, want %t", got, tc.want)
			}
		})
	}
}

// timedProxy forwards to the fake and decides when the group create lands
// and whether its 201 reaches the runner.
type timedProxy struct {
	t           *testing.T
	sender      *formalProxy
	timing      string
	interrupt   context.CancelFunc
	queued      chan formalRequest
	answered    atomic.Bool
	answeredUID string
}

func (p *timedProxy) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	body, err := io.ReadAll(req.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	call := formalRequest{req.Method, req.URL.RequestURI(), req.Header.Clone(), body}
	if p.answered.Load() {
		p.stop(w)
		return
	}
	if req.Method == http.MethodPost && req.URL.Path == formalGroupCollection {
		p.create(w, call)
		return
	}
	reply, err := p.sender.send(req.Context(), call)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	p.relay(w, reply)
}

func (p *timedProxy) create(w http.ResponseWriter, call formalRequest) {
	if p.timing == "late-admission" {
		p.queued <- call
		p.stop(w)
		return
	}
	reply, err := p.sender.send(p.t.Context(), call)
	if err != nil || reply.status != http.StatusCreated {
		http.Error(w, fmt.Sprintf("early replacement create: %d %v", reply.status, err), http.StatusBadGateway)
		return
	}
	p.queued <- formalRequest{}
	if p.timing == "admitted-reply-dropped" {
		p.stop(w)
		return
	}
	var row formalRow
	if err := json.Unmarshal(reply.body, &row); err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	p.answeredUID = row.UID
	p.answered.Store(true)
	p.relay(w, reply)
}

// stop interrupts the runner and drops the request it was waiting on.
func (p *timedProxy) stop(w http.ResponseWriter) {
	p.interrupt()
	var err error
	if dropConnection(w, &err); err != nil {
		p.t.Error(err)
	}
}

func (p *timedProxy) relay(w http.ResponseWriter, reply formalReply) {
	for header, values := range reply.header {
		w.Header()[header] = values
	}
	w.WriteHeader(reply.status)
	if _, err := w.Write(reply.body); err != nil {
		p.t.Error(err)
	}
}

// deliverLate sends a create the proxy held back until the runner stopped.
func (p *timedProxy) deliverLate() {
	select {
	case call := <-p.queued:
		if p.timing != "late-admission" {
			return
		}
		reply, err := p.sender.send(p.t.Context(), call)
		if err != nil || reply.status != http.StatusCreated {
			p.t.Fatalf("late replacement create: HTTP %d, %v", reply.status, err)
		}
	default:
		p.t.Fatal("runner stopped before dispatching the modeled create")
	}
}

// Suspect a from the round 2 check: an instance group create records the UID
// its 201 answered, then waits and reads back by ID alone, and saves the
// readback's UID without comparing the two. Here another tool deletes the new
// group and makes its own under the same ID while the provider waits. The
// create must not end holding the other tool's group.
func TestAnInstanceGroupCreateKeepsTheUIDItWasAnswered(t *testing.T) {
	if os.Getenv("FORMAL_REPLACEMENT_REPLAY") == "" {
		t.Skip("set FORMAL_REPLACEMENT_REPLAY=1 to run the instance group create identity check")
	}
	fake := startLifecycleFake(t)
	for _, swap := range []bool{false, true} {
		t.Run(fmt.Sprintf("swapped=%v", swap), func(t *testing.T) {
			id := fmt.Sprintf("formal-group-swap-%v", swap)
			p := &swapProxy{t: t, swap: swap, sender: &formalProxy{fake: fake, path: formalGroupCollection + "/" + id}}
			proxy := httptest.NewServer(p)
			defer proxy.Close()
			run := lifecycleGroupRun(t, proxy.URL, id, fake, 1, 1)
			null := tftypes.NewValue(run.obj, nil)
			created := run.apply(t.Context(), null, run.plan(null, nil))
			ours, theirs := p.uids(t, created)
			held := heldUIDOf(t, created)
			errs := diagnosticErrors(created.diags)
			t.Logf("answered UID %s, other tool's UID %q, state holds %q, errors %d", ours, theirs, held, len(errs))
			switch {
			case !swap && (len(errs) != 0 || held != ours):
				t.Fatalf("control: state holds %q, want %q, errors %v", held, ours, errs)
			case swap && held == theirs:
				destroyed := run.destroy(created.state, created.private)
				left, err := p.sender.inspect(t.Context())
				t.Fatalf("the create ended holding the other tool's group %s, not the %s it was answered, with %d errors. "+
					"A destroy then ended with %d errors and left UID %q (read error %v)",
					theirs, ours, len(errs), len(diagnosticErrors(destroyed.diags)), left.UID, err)
			case swap && held != ours:
				t.Fatalf("the create ended holding %q, want the %s it was answered", held, ours)
			case swap:
				checkDestroyKeepsTheirs(t, run, created, p.sender, theirs)
			}
		})
	}
}

// checkDestroyKeepsTheirs runs what terraform destroy does next, a refresh and
// then a delete of whatever state still holds, and needs the other tool's
// group still there after it.
func checkDestroyKeepsTheirs(t *testing.T, run *protocolRun, created applied, sender *formalProxy, theirs string) {
	t.Helper()
	refreshed, private := run.read(created.state, created.private)
	errs := 0
	if !refreshed.IsNull() {
		errs = len(diagnosticErrors(run.destroy(refreshed, private).diags))
	}
	left, err := sender.inspect(t.Context())
	if err != nil || left.UID != theirs {
		t.Fatalf("a refresh and destroy after the create left %q, want the other tool's %s untouched (%d errors, read error %v)",
			left.UID, theirs, errs, err)
	}
}

// heldUIDOf is the UID state binds the group to: the uid attribute, or the
// one private state keeps when an apply ends before it sets the attribute.
func heldUIDOf(t *testing.T, created applied) string {
	t.Helper()
	held := ""
	if created.state.IsNull() {
		return held
	}
	var attrs map[string]tftypes.Value
	if err := created.state.As(&attrs); err != nil {
		t.Fatal(err)
	}
	if err := attrs["uid"].As(&held); err != nil {
		t.Fatal(err)
	}
	var private map[string][]byte
	if held == "" && json.Unmarshal(created.private, &private) == nil {
		if err := json.Unmarshal(private[uidKey.name], &held); err != nil {
			t.Fatal(err)
		}
	}
	return held
}

// swapProxy forwards to the fake. With swap set, at the provider's first
// read after its create was answered, it has another tool replace the group.
type swapProxy struct {
	t      *testing.T
	swap   bool
	sender *formalProxy

	mu       sync.Mutex
	post     formalRequest
	answered string
	made     string
	swapped  bool
	failed   error
}

func (p *swapProxy) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	body, err := io.ReadAll(req.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	call := formalRequest{req.Method, req.URL.RequestURI(), req.Header.Clone(), body}
	p.maybeSwap(req, call)
	reply, err := p.sender.send(req.Context(), call)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	if req.Method == http.MethodPost && req.URL.Path == formalGroupCollection && reply.status == http.StatusCreated {
		p.recordAnswer(call, reply)
	}
	for header, values := range reply.header {
		w.Header()[header] = values
	}
	w.WriteHeader(reply.status)
	if _, err := w.Write(reply.body); err != nil {
		p.t.Error(err)
	}
}

func (p *swapProxy) maybeSwap(req *http.Request, call formalRequest) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.swap && !p.swapped && p.answered != "" && req.Method == http.MethodGet && req.URL.Path == p.sender.path {
		p.swapped = true
		p.made, p.failed = replaceUnderTheID(req, p.sender, call, p.post)
	}
}

func (p *swapProxy) recordAnswer(call formalRequest, reply formalReply) {
	var row formalRow
	if err := json.Unmarshal(reply.body, &row); err != nil {
		p.t.Error(err)
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.post, p.answered = call, row.UID
}

// uids returns the UID the create was answered and the other tool's, and
// fails the test if the setup didn't happen as planned.
func (p *swapProxy) uids(t *testing.T, created applied) (string, string) {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case p.failed != nil:
		t.Fatalf("replacing the group out of band: %v", p.failed)
	case p.answered == "":
		t.Fatalf("the create was never answered 201: %s", protoDiagText(created.diags))
	case p.swap && (p.made == "" || p.made == p.answered):
		t.Fatalf("the other tool's group has UID %q, want a new one beside ours %q", p.made, p.answered)
	}
	return p.answered, p.made
}

// replaceUnderTheID waits for the provider's group to settle, deletes it, waits
// for it to go, and creates another under the same ID, as a second tool would.
// It returns the new group's UID.
func replaceUnderTheID(req *http.Request, sender *formalProxy, get, post formalRequest) (string, error) {
	ctx := req.Context()
	read := func() (formalReply, error) { return sender.send(ctx, get) }
	settle := func(done func(formalReply) bool) error {
		for range 200 {
			reply, err := read()
			if err != nil {
				return err
			}
			if done(reply) {
				return nil
			}
		}
		return fmt.Errorf("the group never settled")
	}
	// A project reports status where other kinds report state.
	active := func(r formalReply) bool {
		return bytes.Contains(r.body, []byte(`"state":"active"`)) || bytes.Contains(r.body, []byte(`"status":"active"`))
	}
	if err := settle(active); err != nil {
		return "", err
	}
	deleted, err := sender.send(ctx, formalRequest{http.MethodDelete, get.path, get.header, nil})
	if err != nil || deleted.status >= 300 {
		return "", fmt.Errorf("delete: %d %v", deleted.status, err)
	}
	if err = settle(func(r formalReply) bool { return r.status == http.StatusNotFound }); err != nil {
		return "", err
	}
	made, err := sender.send(ctx, post)
	if err != nil || made.status != http.StatusCreated {
		return "", fmt.Errorf("second create: %d %v %s", made.status, err, made.body)
	}
	var row formalRow
	err = json.Unmarshal(made.body, &row)
	return row.UID, err
}

// A destroy reads its plan's refresh, then sends DELETE by ID. If another tool
// replaces the group in between, the destroy must not delete the other tool's
// group. The cluster's delete reads and checks the UID first. This checks the
// instance group's.
func TestAnInstanceGroupDestroyLeavesAGroupMadeSinceThePlan(t *testing.T) {
	if os.Getenv("FORMAL_REPLACEMENT_REPLAY") == "" {
		t.Skip("set FORMAL_REPLACEMENT_REPLAY=1 to run the instance group destroy identity check")
	}
	fake := startLifecycleFake(t)
	id := "formal-group-destroy-swap"
	p := &swapProxy{t: t, sender: &formalProxy{fake: fake, path: formalGroupCollection + "/" + id}}
	proxy := httptest.NewServer(p)
	defer proxy.Close()
	run := lifecycleGroupRun(t, proxy.URL, id, fake, 1, 1)
	null := tftypes.NewValue(run.obj, nil)
	created := run.apply(t.Context(), null, run.plan(null, nil))
	if errs := diagnosticErrors(created.diags); len(errs) != 0 || created.state.IsNull() {
		t.Fatalf("create: %v", errs)
	}
	refreshed, private := run.read(created.state, created.private)
	p.mu.Lock()
	post := p.post
	p.mu.Unlock()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, proxy.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	get := formalRequest{http.MethodGet, p.sender.path, post.header, nil}
	theirs, err := replaceUnderTheID(req, p.sender, get, post)
	if err != nil {
		t.Fatalf("another tool replacing the group: %v", err)
	}
	destroyed := run.destroy(refreshed, private)
	left, err := p.sender.inspect(t.Context())
	if err != nil || left.UID != theirs {
		t.Fatalf("the destroy planned for our group left %q, want the other tool's %s untouched (errors %v, read error %v)",
			left.UID, theirs, diagnosticErrors(destroyed.diags), err)
	}
}
