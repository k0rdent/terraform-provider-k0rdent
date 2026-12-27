package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// A create or delete that outlives the run waiting for it is picked up by the
// next run, and never sent twice. These go through the plugin protocol,
// because the marker that carries a create from one run to the next lives in
// private state, which the framework carries, and because what Terraform does
// with an answer (taint it, hold it to the plan) is decided on what crosses
// the protocol.

// slowPlatform serves one object of a kind that waits. It accepts the create
// and reads `creating` until settle is called, then `active`. A delete puts
// it `deleting` until reap is called, then it's gone. A create's tags, the
// create token among them, are kept and read back, as the platform does.
// Every request is recorded. When interrupt is set, it runs on the next read
// of an existing object after any reads specified by readsBeforeInterrupt.
type slowPlatform struct {
	t                    *testing.T
	id                   string
	body                 map[string]any
	mu                   sync.Mutex
	state                string // "" before the create and after the reap
	requests             []string
	interrupt            func()
	readsBeforeInterrupt int
	createState          string
	accessToken          string
	conflictOnCreate     bool
	answer               func(r *http.Request, body map[string]any)
	readFailure          int
	posted               bool
}

func (p *slowPlatform) settle() { p.set("active") }
func (p *slowPlatform) reap()   { p.set("") }

func (p *slowPlatform) set(state string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.state = state
}

// A timed-out apply can return while its last HTTP request is still running.
func (p *slowPlatform) setAnswer(answer func(*http.Request, map[string]any)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.answer = answer
}

func (p *slowPlatform) setField(key string, value any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.body[key] = value
}

func (p *slowPlatform) refuseRead(status ...int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.readFailure = http.StatusForbidden
	if len(status) != 0 {
		p.readFailure = status[0]
	}
}

func (p *slowPlatform) serve() *httptest.Server {
	server := httptest.NewServer(p.handler())
	p.t.Cleanup(server.Close)
	return server
}

func (p *slowPlatform) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/auth/token") {
			token := p.accessToken
			if token == "" {
				token = "t"
			}
			writeJSON(w, map[string]any{"access_token": token, "token_type": "Bearer", "expires_in": 900})
			return
		}
		p.mu.Lock()
		p.requests = append(p.requests, r.Method+" "+r.URL.Path)
		ours := strings.HasSuffix(r.URL.Path, "/"+p.id)
		var interrupt func()
		if r.Method == http.MethodGet && ours && p.state != "" {
			if p.readsBeforeInterrupt == 0 {
				interrupt, p.interrupt = p.interrupt, nil
			} else {
				p.readsBeforeInterrupt--
			}
		}
		switch {
		case r.Method == http.MethodPost && !strings.HasSuffix(r.URL.Path, "/cancel"):
			if p.conflictOnCreate && p.state != "" {
				p.mu.Unlock()
				writeTestError(p.t, w, http.StatusConflict, "already exists")
				return
			}
			p.state, p.posted = "creating", true
			if p.createState != "" {
				p.state = p.createState
			}
			var sent struct {
				Tags map[string]any `json:"tags"`
			}
			if json.NewDecoder(r.Body).Decode(&sent) == nil && sent.Tags != nil {
				p.body["tags"] = sent.Tags
			}
		case r.Method == http.MethodPatch && ours && p.state != "":
			var sent struct {
				Tags map[string]any `json:"tags"`
			}
			if json.NewDecoder(r.Body).Decode(&sent) == nil && sent.Tags != nil {
				p.body["tags"] = sent.Tags
			}
		case r.Method == http.MethodDelete && ours && p.state != "":
			p.state = "deleting"
		}
		state, readFailure := p.state, 0
		if !p.posted && state == "" && ours && r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/networking/vpcs/"+p.id) {
			state = "active" // The VPC is there before anything binds to it.
		}
		if r.Method == http.MethodGet {
			readFailure = p.readFailure
		}
		body := map[string]any{}
		for k, v := range p.body {
			body[k] = v
		}
		// Snapshot the hook with the body. Hooks can call methods that lock p.mu.
		answer := p.answer
		p.mu.Unlock()

		if interrupt != nil {
			interrupt()
		}
		body["state"] = state
		// The platform names what a create made. The binding creates nothing.
		if body["uid"] == nil && (!strings.Contains(r.URL.Path, "/networking/vpcs/") || strings.Contains(r.URL.Path, "/peerings")) {
			body["uid"] = "00000000-0000-4000-8000-00000000000b"
		}
		if answer != nil {
			answer(r, body)
		}
		switch {
		case r.Method == http.MethodPost:
			// The binding's POST answers 202, every create 201.
			status := http.StatusCreated
			if strings.Contains(r.URL.Path, "/networking/vpcs/") && !strings.Contains(r.URL.Path, "/peerings") {
				status = http.StatusAccepted
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			if err := json.NewEncoder(w).Encode(body); err != nil {
				p.t.Errorf("write: %v", err)
			}
		case r.Method == http.MethodDelete && state != "":
			w.WriteHeader(http.StatusNoContent)
		case ours && readFailure != 0:
			writeTestError(p.t, w, readFailure, "fixture: read failed")
		case ours && state != "":
			writeJSON(w, body)
		case ours, r.Method != http.MethodGet:
			writeTestError(p.t, w, http.StatusNotFound, "not found")
		default:
			// A list a read or a wait consults on the side, such as the
			// cluster's VPCs or its runtime events: empty.
			writeJSON(w, map[string]any{"items": []any{}})
		}
	})
}

func (p *slowPlatform) sent(method, suffix string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, r := range p.requests {
		if strings.HasPrefix(r, method+" ") && strings.HasSuffix(r, suffix) {
			n++
		}
	}
	return n
}

// protocolRun is one configured provider and one resource type, driven the
// way Terraform drives it.
type protocolRun struct {
	t        *testing.T
	ps       tfprotov6.ProviderServer
	typeName string
	obj      tftypes.Object
	config   tftypes.Value
	// inputs are the attributes that the provider never computes.
	inputs map[string]bool

	// Terraform starts the provider's configuration again for every plan and
	// every apply. configure does that, and planned says this one has a plan.
	configure func()
	planned   bool
}

func newProtocolRun(t *testing.T, endpoint, suffix string, set map[string]tftypes.Value, timeouts map[string]string) *protocolRun {
	t.Helper()
	p := &ownedVPCWaitProvider{t: t, aiProvider: &aiProvider{version: "test", lookupEnv: envMap(saEnv(nil))}}
	return newProtocolRunWithProvider(t, endpoint, suffix, set, timeouts, p)
}

func newProtocolRunWithProvider(t *testing.T, endpoint, suffix string, set map[string]tftypes.Value, timeouts map[string]string, p provider.Provider) *protocolRun {
	t.Helper()
	return newProtocolRunWithProviderWrapper(t, endpoint, suffix, set, timeouts, p, nil)
}

func newProtocolRunWithProviderWrapper(t *testing.T, endpoint, suffix string, set map[string]tftypes.Value,
	timeouts map[string]string, p provider.Provider, wrap func(tfprotov6.ProviderServer) tfprotov6.ProviderServer,
) *protocolRun {
	t.Helper()
	ctx := context.Background()
	ps, err := providerserver.NewProtocol6WithError(p)()
	if err != nil {
		t.Fatal(err)
	}
	if wrap != nil {
		ps = wrap(ps)
	}
	schemas, err := ps.GetProviderSchema(ctx, &tfprotov6.GetProviderSchemaRequest{})
	if err != nil {
		t.Fatal(err)
	}
	providerConfig := nullObjectWith(t, schemas.Provider.ValueType(), map[string]string{
		"endpoint": endpoint, "region": "test", "project": "test", "poll_interval": "5ms",
	})
	configure := func() {
		t.Helper()
		configured, err := ps.ConfigureProvider(ctx, &tfprotov6.ConfigureProviderRequest{Config: providerConfig})
		if err != nil || len(diagnosticErrors(configured.Diagnostics)) > 0 {
			t.Fatalf("configure: %v %v", err, diagnosticErrors(configured.Diagnostics))
		}
	}
	configure()
	typeName := ResourceName(suffix)
	obj, ok := schemas.ResourceSchemas[typeName].ValueType().(tftypes.Object)
	if !ok {
		t.Fatalf("%s isn't an object", typeName)
	}
	inputs := map[string]bool{}
	for _, a := range schemas.ResourceSchemas[typeName].Block.Attributes {
		inputs[a.Name] = !a.Computed
	}
	values := map[string]tftypes.Value{}
	for name, at := range obj.AttributeTypes {
		values[name] = tftypes.NewValue(at, nil)
	}
	for name, v := range set {
		values[name] = v
	}
	timeoutsType, ok := obj.AttributeTypes["timeouts"].(tftypes.Object)
	if !ok {
		if len(timeouts) > 0 {
			t.Fatalf("%s has no timeouts block", typeName)
		}
		return &protocolRun{t: t, ps: ps, typeName: typeName, obj: obj, inputs: inputs, config: tftypes.NewValue(obj, values), configure: configure}
	}
	limits := map[string]tftypes.Value{}
	for name, at := range timeoutsType.AttributeTypes {
		limits[name] = tftypes.NewValue(at, nil)
		if d, set := timeouts[name]; set {
			limits[name] = tftypes.NewValue(at, d)
		}
	}
	values["timeouts"] = tftypes.NewValue(timeoutsType, limits)
	return &protocolRun{t: t, ps: ps, typeName: typeName, obj: obj, inputs: inputs, config: tftypes.NewValue(obj, values), configure: configure}
}

func (r *protocolRun) dynamic(v tftypes.Value) *tfprotov6.DynamicValue {
	r.t.Helper()
	dv, err := tfprotov6.NewDynamicValue(r.obj, v)
	if err != nil {
		r.t.Fatal(err)
	}
	return &dv
}

func (r *protocolRun) value(dv *tfprotov6.DynamicValue) tftypes.Value {
	r.t.Helper()
	if dv == nil {
		return tftypes.NewValue(r.obj, nil)
	}
	v, err := dv.Unmarshal(r.obj)
	if err != nil {
		r.t.Fatal(err)
	}
	return v
}

// proposed is the new state Terraform proposes to a plan: the configuration,
// with prior state for what the configuration leaves null and the provider
// computes. An attribute that is only an input stays null.
func (r *protocolRun) proposed(prior tftypes.Value) tftypes.Value {
	if prior.IsNull() {
		return r.config
	}
	var set, merged map[string]tftypes.Value
	if err := r.config.As(&set); err != nil {
		r.t.Fatal(err)
	}
	if err := proposedValue(r.t, r.config, prior).As(&merged); err != nil {
		r.t.Fatal(err)
	}
	for name, v := range set {
		if v.IsNull() && r.inputs[name] {
			merged[name] = v
		}
	}
	return tftypes.NewValue(r.obj, merged)
}

// proposedValue merges one object: an attribute the configuration leaves null
// takes prior state's value, and a nested object both set is merged the same
// way, as Terraform does for the computed attributes inside it.
func proposedValue(t *testing.T, config, prior tftypes.Value) tftypes.Value {
	t.Helper()
	if prior.IsNull() || !prior.IsKnown() {
		return config
	}
	var set, state map[string]tftypes.Value
	if err := config.As(&set); err != nil {
		t.Fatal(err)
	}
	if err := prior.As(&state); err != nil {
		t.Fatal(err)
	}
	out := make(map[string]tftypes.Value, len(set))
	for name, v := range set {
		_, nested := v.Type().(tftypes.Object)
		switch {
		case v.IsNull():
			out[name] = state[name]
		case nested:
			out[name] = proposedValue(t, v, state[name])
		default:
			out[name] = v
		}
	}
	return tftypes.NewValue(config.Type(), out)
}

type protoPlan struct {
	state    tftypes.Value
	private  []byte
	replace  []*tftypes.AttributePath
	warnings []string
}

func (r *protocolRun) plan(prior tftypes.Value, private []byte) protoPlan {
	r.t.Helper()
	p, errs := r.tryPlan(prior, private)
	if len(errs) > 0 {
		r.t.Fatalf("plan: %v", errs)
	}
	return p
}

// configureWith configures the provider for this walk and the ones after it.
func (r *protocolRun) configureWith(configure func()) {
	r.t.Helper()
	r.configure, r.planned = configure, false
	configure()
}

// tryPlan is a plan of its own, for one address.
func (r *protocolRun) tryPlan(prior tftypes.Value, private []byte) (protoPlan, []string) {
	r.t.Helper()
	if r.planned && r.configure != nil {
		r.configure()
	}
	return r.tryPlanBeside(prior, private)
}

// tryPlanBeside plans another address in the plan that's under way.
func (r *protocolRun) tryPlanBeside(prior tftypes.Value, private []byte) (protoPlan, []string) {
	r.t.Helper()
	r.planned = true
	resp, err := r.ps.PlanResourceChange(context.Background(), &tfprotov6.PlanResourceChangeRequest{
		TypeName: r.typeName, PriorState: r.dynamic(prior), ProposedNewState: r.dynamic(r.proposed(prior)),
		Config: r.dynamic(r.config), PriorPrivate: private,
	})
	if err != nil {
		r.t.Fatal(err)
	}
	if errs := diagnosticErrors(resp.Diagnostics); len(errs) > 0 {
		return protoPlan{}, errs
	}
	var warnings []string
	for _, d := range resp.Diagnostics {
		if d.Severity == tfprotov6.DiagnosticSeverityWarning {
			warnings = append(warnings, d.Summary+": "+d.Detail)
		}
	}
	return protoPlan{
		state: r.value(resp.PlannedState), private: resp.PlannedPrivate, replace: resp.RequiresReplace,
		warnings: warnings,
	}, nil
}

// replanTainted is the plan Terraform makes for a tainted object: a create,
// with no prior state, which it turns into a replacement afterwards.
func (r *protocolRun) replanTainted() (protoPlan, []string) {
	r.t.Helper()
	return r.tryPlan(tftypes.NewValue(r.obj, nil), nil)
}

func (r *protocolRun) validate() []string {
	r.t.Helper()
	resp, err := r.ps.ValidateResourceConfig(context.Background(), &tfprotov6.ValidateResourceConfigRequest{
		TypeName: r.typeName, Config: r.dynamic(r.config),
	})
	if err != nil {
		r.t.Fatal(err)
	}
	return diagnosticErrors(resp.Diagnostics)
}

type applied struct {
	state   tftypes.Value
	private []byte
	diags   []*tfprotov6.Diagnostic
}

func (r *protocolRun) apply(ctx context.Context, prior tftypes.Value, p protoPlan) applied {
	r.t.Helper()
	resp, err := r.ps.ApplyResourceChange(ctx, &tfprotov6.ApplyResourceChangeRequest{
		TypeName: r.typeName, PriorState: r.dynamic(prior), PlannedState: r.dynamic(p.state),
		Config: r.dynamic(r.config), PlannedPrivate: p.private,
	})
	if err != nil {
		r.t.Fatal(err)
	}
	return applied{state: r.value(resp.NewState), private: resp.Private, diags: resp.Diagnostics}
}

func (r *protocolRun) destroy(prior tftypes.Value, private []byte) applied {
	r.t.Helper()
	null := tftypes.NewValue(r.obj, nil)
	return r.apply(context.Background(), prior, protoPlan{state: null, private: private})
}

func (r *protocolRun) read(current tftypes.Value, private []byte) (tftypes.Value, []byte) {
	r.t.Helper()
	resp, err := r.ps.ReadResource(context.Background(), &tfprotov6.ReadResourceRequest{
		TypeName: r.typeName, CurrentState: r.dynamic(current), Private: private,
	})
	if err != nil {
		r.t.Fatal(err)
	}
	if errs := diagnosticErrors(resp.Diagnostics); len(errs) > 0 {
		r.t.Fatalf("read: %v", errs)
	}
	return r.value(resp.NewState), resp.Private
}

// conforms is Terraform's check on an apply that succeeds: every value the
// plan knew is the value the apply returned, or the apply fails with
// "Provider produced inconsistent result after apply".
func conforms(t *testing.T, plan, got tftypes.Value) {
	t.Helper()
	filled, err := tftypes.Transform(plan, func(p *tftypes.AttributePath, v tftypes.Value) (tftypes.Value, error) {
		if v.IsKnown() {
			return v, nil
		}
		at, _, err := tftypes.WalkAttributePath(got, p)
		if err != nil {
			return v, err
		}
		value, ok := at.(tftypes.Value)
		if !ok {
			return v, fmt.Errorf("%s isn't a value in the result", p)
		}
		return value, nil
	})
	if err != nil {
		t.Fatalf("comparing the plan with the result: %v", err)
	}
	if !filled.Equal(got) {
		diffs, err := filled.Diff(got)
		if err != nil {
			t.Fatalf("diffing the plan with the result: %v", err)
		}
		for _, d := range diffs {
			t.Errorf("the result moved a value the plan knew, at %s: planned %v, got %v", d.Path, d.Value1, d.Value2)
		}
	}
}

func stateOf(t *testing.T, v tftypes.Value) string {
	t.Helper()
	var attrs map[string]tftypes.Value
	if err := v.As(&attrs); err != nil {
		t.Fatal(err)
	}
	if !attrs["state"].IsKnown() {
		return "(known after apply)"
	}
	var s *string
	if err := attrs["state"].As(&s); err != nil {
		t.Fatal(err)
	}
	if s == nil {
		return "(null)"
	}
	return *s
}

// The kinds that build hardware, first among every kind that waits, with the
// body a read answers: pendingKinds' with the pools the plan asks for.
var hardwareKinds = map[string]struct {
	suffix, id string
	pools      []any
}{
	"cluster":        {clusterResourceSuffix, "c1", []any{}},
	"instance group": {instanceGroupResourceSuffix, "g1", []any{map[string]any{"nodePool": "workers", "desiredCount": 1}}},
}

func hardwarePlatform(t *testing.T, kind string) *slowPlatform {
	hw := hardwareKinds[kind]
	body := map[string]any{}
	for k, v := range pendingKinds()[kind].body {
		body[k] = v
	}
	body["nodePools"] = hw.pools
	return &slowPlatform{t: t, id: hw.id, body: body}
}

func hardwareRun(t *testing.T, kind string, platform *slowPlatform, extra map[string]tftypes.Value, timeouts map[string]string) *protocolRun {
	t.Helper()
	k := pendingKinds()[kind]
	set := k.plan(t, k.build(&Meta{}))
	for name, v := range extra {
		set[name] = v
	}
	return newProtocolRun(t, platform.serve().URL, hardwareKinds[kind].suffix, set, timeouts)
}

func containsAll(t *testing.T, what, text string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(text, want) {
			t.Errorf("%s does not say %q:\n%s", what, want, text)
		}
	}
}

// The whole sequence a user sees when a create outlives its timeout:
//
//   - the plan to create reads the id, finds nothing (404), and plans a create
//   - the apply sends it and the wait stops on its timeout: an error, so the
//     run exits 1, with the object in state for Terraform to taint, naming the
//     state it was in and the untaint and apply to run next
//   - `terraform apply` without the untaint plans the tainted object's
//     replacement as a create, which reads the id, finds it still `creating`,
//     and is refused with the same advice, so nothing is destroyed
//   - after `terraform untaint`, whether or not private state came with it,
//     the plan is an update that waits, its apply finishes the same object,
//     and one create was sent in all
func TestACreateThatStopsWaitingResumesAfterAnUntaint(t *testing.T) {
	for kind := range hardwareKinds {
		t.Run(kind+" whose wait times out", func(t *testing.T) {
			platform := hardwarePlatform(t, kind)
			run := hardwareRun(t, kind, platform, nil, map[string]string{"create": "200ms", "update": "200ms"})
			null := tftypes.NewValue(run.obj, nil)

			create := run.plan(null, nil)
			if n := platform.sent(http.MethodGet, "/"+platform.id); n == 0 {
				t.Error("the plan to create didn't read the id first")
			}
			first := run.apply(context.Background(), null, create)
			errs := strings.Join(diagnosticErrors(first.diags), "\n")
			if errs == "" {
				t.Fatal("a create still running succeeded, so a pipeline would read it as ready")
			}
			containsAll(t, "the create's error", errs, "is still being created",
				"still be running", "tainted", "terraform untaint <address>\n    terraform apply",
				"Don't run `terraform apply` first", "still `creating`", "`timeouts`")
			if first.state.IsNull() {
				t.Fatal("nothing went to state, so the next run can't find the object")
			}

			// The apply that forgot the untaint plans the replacement, which
			// is also the plan `terraform destroy` refreshes with, so it
			// passes, and warns before the approval that it can destroy the
			// create, with the untaint that keeps it.
			replace, refused := run.replanTainted()
			if len(refused) > 0 {
				t.Fatalf("the plan to replace the tainted %s was refused, so a destroy would be too: %v", kind, refused)
			}
			containsAll(t, "the replacing plan's warning", strings.Join(replace.warnings, "\n"),
				"is still being created",
				"terraform untaint <address>\n    terraform apply")

			// After the untaint, carry the proven identity through refresh and plan.
			refreshed, proof := run.read(first.state, first.private)
			if got := stateOf(t, refreshed); got != "creating" {
				t.Errorf("the refresh reads %q, want creating", got)
			}
			resume := run.plan(refreshed, proof)
			if len(resume.replace) > 0 {
				t.Fatalf("the plan replaces the object over %v", resume.replace)
			}
			if got := stateOf(t, resume.state); got != "(known after apply)" {
				t.Errorf("planned state = %s, want it known after apply, so the plan is an update", got)
			}

			platform.settle()
			second := run.apply(context.Background(), refreshed, resume)
			if errs := diagnosticErrors(second.diags); len(errs) > 0 {
				t.Fatalf("the resumed apply failed: %v", errs)
			}
			if got := stateOf(t, second.state); got != "active" {
				t.Errorf("state after the resumed apply = %q, want active", got)
			}
			conforms(t, resume.state, second.state)

			settled, private := run.read(second.state, second.private)
			if after := run.plan(settled, private); !after.state.Equal(settled) {
				diffs, err := after.state.Diff(settled)
				t.Errorf("the plan after the resume still has changes: %v %v", diffs, err)
			}
			if n := platform.sent(http.MethodPost, ""); n != 1 {
				t.Errorf("%d creates sent, want one", n)
			}
			if n := platform.sent(http.MethodDelete, ""); n != 0 {
				t.Errorf("%d deletes sent, want none", n)
			}
		})
	}
}

// A CI cancel or a job timeout interrupts the run. A create that recorded a
// verified UID is kept untainted, as a kept timeout is, so the next ordinary
// apply waits for the same object instead of cancelling and deleting it. That
// holds by default, and with `on_create_timeout = "keep"` or a `create_token`.
func TestAnInterruptedCreateIsKept(t *testing.T) {
	for name, tc := range map[string]struct {
		kind string
		set  map[string]tftypes.Value
	}{
		"keep": {kind: "cluster", set: map[string]tftypes.Value{
			onCreateTimeoutAttribute: tftypes.NewValue(tftypes.String, createTimeoutKeeps)}},
		"create_token": {kind: "cluster", set: map[string]tftypes.Value{
			createTokenAttribute: tftypes.NewValue(tftypes.String, "interrupt-token")}},
		"default":                {kind: "cluster"},
		"instance group default": {kind: "instance group"},
	} {
		t.Run(name, func(t *testing.T) {
			platform := hardwarePlatform(t, tc.kind)
			run := hardwareRun(t, tc.kind, platform, tc.set, nil)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			null := tftypes.NewValue(run.obj, nil)
			planned := run.plan(null, nil)
			platform.mu.Lock()
			platform.interrupt = cancel
			platform.mu.Unlock()

			first := run.apply(ctx, null, planned)
			checkInterruptedCreateAnswer(t, first, tc.kind)

			resumeInterruptedCreate(t, platform, run, first, tc.kind)
		})
	}
}

func checkInterruptedCreateAnswer(t *testing.T, first applied, kind string) {
	t.Helper()
	if first.state.IsNull() {
		t.Fatal("the interrupted create left no state")
	}
	errs := strings.Join(diagnosticErrors(first.diags), "\n")
	if errs != "" {
		t.Fatalf("the interrupted create returned an error, so Terraform taints it: %s", errs)
	}
	var warnings []string
	for _, d := range first.diags {
		warnings = append(warnings, d.Summary+": "+d.Detail)
	}
	containsAll(t, "the interrupted create's warning", strings.Join(warnings, "\n"),
		"still being created", "The run was interrupted while the "+kind+" was `creating`", "untainted")
	if got := stateOf(t, first.state); got != "creating" {
		t.Errorf("recorded state = %q, want creating", got)
	}
}

func resumeInterruptedCreate(t *testing.T, platform *slowPlatform, run *protocolRun, first applied, kind string) {
	t.Helper()
	refreshed, private := run.read(first.state, first.private)
	resume := run.plan(refreshed, private)
	if len(resume.replace) > 0 {
		t.Fatalf("the next plan replaces the %s over %v", kind, resume.replace)
	}
	if got := stateOf(t, resume.state); got != "(known after apply)" {
		t.Errorf("planned state = %s, want it known after apply, so the plan is an update that waits", got)
	}
	platform.settle()
	second := run.apply(context.Background(), refreshed, resume)
	if errs := diagnosticErrors(second.diags); len(errs) > 0 {
		t.Fatalf("the resumed apply failed: %v", errs)
	}
	if got := stateOf(t, second.state); got != "active" {
		t.Errorf("state after the resumed apply = %q, want active", got)
	}
	if n := platform.sent(http.MethodPost, ""); n != 1 {
		t.Errorf("%d creates sent, want one", n)
	}
	if n := platform.sent(http.MethodDelete, ""); n != 0 {
		t.Errorf("%d deletes sent, want none", n)
	}
	if n := platform.sent(http.MethodPost, "/cancel"); n != 0 {
		t.Errorf("%d cancels sent, want none", n)
	}
}

// On Terraform 1.16 and 1.17 an interrupt can reach the provider before
// Terraform marks its run stopped. A create that answers in that gap is taken
// as final: the run ends `Apply complete!` with exit 0 and no `execution
// halted`. So with `keep` or a `create_token`, the interrupted create's answer
// must stand on its own. It holds the cluster and its UID with no error, and a
// refresh and plan from it give the same update that waits as after a halted
// run, not an empty plan or a replacement. StopProvider cancels the context of
// every call in flight (terraform-plugin-go tf6server stoppableContext), which
// this test does directly.
func TestAnInterruptedCreateTakenAsFinalKeepsTheClusterAndPlansTheWait(t *testing.T) {
	t.Parallel()
	for name, set := range map[string]map[string]tftypes.Value{
		"keep":         {onCreateTimeoutAttribute: str(createTimeoutKeeps)},
		"create_token": {createTokenAttribute: str("interrupt-token")},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			platform := hardwarePlatform(t, "cluster")
			uid, ok := platform.body["uid"].(string)
			if !ok {
				t.Fatal("the platform fixture has no UID")
			}
			// A long create timeout, so only the interrupt can end the wait.
			run := hardwareRun(t, "cluster", platform, set, map[string]string{"create": "10m"})
			answer := interruptedCreate(run, platform)
			answerHoldsTheCluster(t, answer, uid)
			nextPlanWaitsForTheCluster(t, run, answer, uid)
			if n := platform.sent(http.MethodPost, ""); n != 1 {
				t.Errorf("%d creates sent, want one", n)
			}
		})
	}
}

// keptInterrupt reports an interrupted create the provider kept: it returned
// no error, so Terraform leaves the row untainted, and warned that the object
// is still being created.
func keptInterrupt(diags []*tfprotov6.Diagnostic) bool {
	if len(diagnosticErrors(diags)) > 0 {
		return false
	}
	for _, d := range diags {
		if d.Severity == tfprotov6.DiagnosticSeverityWarning && strings.Contains(d.Summary, "is still being created") &&
			strings.Contains(d.Detail, "The run was interrupted") && strings.Contains(d.Detail, "untainted") {
			return true
		}
	}
	return false
}

// interruptedCreate plans and applies a create whose context is cancelled at
// its first read after the plan, as StopProvider cancels it.
func interruptedCreate(run *protocolRun, platform *slowPlatform) applied {
	run.t.Helper()
	null := tftypes.NewValue(run.obj, nil)
	planned := run.plan(null, nil)
	return interruptedApply(run, platform, null, planned)
}

func interruptedApply(run *protocolRun, platform *slowPlatform, prior tftypes.Value, planned protoPlan) applied {
	run.t.Helper()
	return interruptApplyAfterReads(run, platform, prior, planned, 0)
}

func interruptApplyAfterReads(run *protocolRun, platform *slowPlatform, prior tftypes.Value, planned protoPlan, reads int) applied {
	run.t.Helper()
	inFlight, stopProvider := context.WithCancel(run.t.Context())
	defer stopProvider()
	platform.mu.Lock()
	platform.interrupt = stopProvider
	platform.readsBeforeInterrupt = reads
	platform.mu.Unlock()
	defer func() {
		platform.mu.Lock()
		platform.interrupt = nil
		platform.readsBeforeInterrupt = 0
		platform.mu.Unlock()
	}()
	return run.apply(inFlight, prior, planned)
}

// answerHoldsTheCluster checks an interrupted create's answer is one Terraform
// can take as final: the cluster, its UID in state and private state, and no
// error.
func answerHoldsTheCluster(t *testing.T, answer applied, uid string) {
	t.Helper()
	if errs := diagnosticErrors(answer.diags); len(errs) > 0 {
		t.Fatalf("the interrupted create answered with errors: %v", errs)
	}
	containsAll(t, "the interrupted create's diagnostics", protoDiagText(answer.diags), "The run was interrupted")
	if answer.state.IsNull() {
		t.Fatal("the interrupted create answered with no cluster")
	}
	if got := valueUID(t, answer.state); got != uid {
		t.Errorf("the answer's uid = %q, want %q", got, uid)
	}
	if got := privateUID(t, answer.private); got != uid {
		t.Errorf("the answer's private state holds uid %q, want %q", got, uid)
	}
	if got := stateOf(t, answer.state); got != creatingState {
		t.Errorf("the answer's state = %q, want %q", got, creatingState)
	}
}

func nextPlanWaitsForTheCluster(t *testing.T, run *protocolRun, answer applied, uid string) {
	t.Helper()
	refreshed, private := run.read(answer.state, answer.private)
	if got := valueUID(t, refreshed); got != uid {
		t.Errorf("the refresh's uid = %q, want %q", got, uid)
	}
	next := run.plan(refreshed, private)
	if len(next.replace) > 0 {
		t.Fatalf("the next plan replaces the cluster over %v", next.replace)
	}
	if got := stateOf(t, next.state); got != "(known after apply)" {
		t.Errorf("the next plan's state = %s, want it known after apply: the update that waits", got)
	}
	if got := valueUID(t, next.state); got != uid {
		t.Errorf("the next plan is for uid %q, want %q", got, uid)
	}
}

func valueUID(t *testing.T, v tftypes.Value) string {
	t.Helper()
	var attrs map[string]tftypes.Value
	if err := v.As(&attrs); err != nil {
		t.Fatal(err)
	}
	var uid string
	if err := attrs["uid"].As(&uid); err != nil {
		t.Fatal(err)
	}
	return uid
}

// privateUID is the UID a response's private state holds for the next run.
func privateUID(t *testing.T, private []byte) string {
	t.Helper()
	var keys map[string][]byte
	if err := json.Unmarshal(private, &keys); err != nil {
		t.Fatalf("private state isn't JSON: %v", err)
	}
	var uid string
	if err := json.Unmarshal(keys["uid"], &uid); err != nil {
		t.Fatalf("private state holds no uid: %v", err)
	}
	return uid
}

// `allow_replace = true` lets the replacement of a tainted object through, so
// a deliberate `terraform apply -replace` still works, and an id the platform
// doesn't hold plans a normal create.
func TestThePlanToCreateReadsTheIDFirst(t *testing.T) {
	for kind := range hardwareKinds {
		t.Run(kind+" that exists, with allow_replace", func(t *testing.T) {
			platform := hardwarePlatform(t, kind)
			platform.set("creating")
			run := hardwareRun(t, kind, platform,
				map[string]tftypes.Value{allowReplaceAttribute: tftypes.NewValue(tftypes.Bool, true)}, nil)
			if _, errs := run.replanTainted(); len(errs) > 0 {
				t.Errorf("allow_replace = true was refused: %v", errs)
			}
		})
		t.Run(kind+" that exists and is active", func(t *testing.T) {
			platform := hardwarePlatform(t, kind)
			platform.set("active")
			run := hardwareRun(t, kind, platform, nil, nil)
			planned, errs := run.replanTainted()
			if kind == "instance group" {
				// No tags to carry a create token, so it passes on its state.
				if len(errs) > 0 {
					t.Fatalf("an active instance group was refused: %v", errs)
				}
				containsAll(t, "the plan's warning", strings.Join(planned.warnings, "\n"),
					"already exists")
				return
			}
			containsAll(t, "the refused plan", strings.Join(errs, "\n"), "already exists", "terraform import")
		})
		t.Run(kind+" that is being deleted", func(t *testing.T) {
			platform := hardwarePlatform(t, kind)
			platform.set("deleting")
			run := hardwareRun(t, kind, platform, nil, nil)
			if _, errs := run.replanTainted(); len(errs) > 0 {
				t.Errorf("an id on its way out was refused: %v", errs)
			}
		})
		t.Run(kind+" that is deleted", func(t *testing.T) {
			platform := hardwarePlatform(t, kind)
			platform.set("deleted")
			run := hardwareRun(t, kind, platform, nil, nil)
			planned, errs := run.replanTainted()
			if len(errs) > 0 {
				t.Errorf("a deleted id was refused: %v", errs)
			}
			if len(planned.warnings) > 0 {
				t.Errorf("a deleted id was warned about: %v", planned.warnings)
			}
		})
		t.Run(kind+" that doesn't exist", func(t *testing.T) {
			platform := hardwarePlatform(t, kind)
			run := hardwareRun(t, kind, platform, nil, nil)
			if _, errs := run.replanTainted(); len(errs) > 0 {
				t.Errorf("a 404 was refused: %v", errs)
			}
		})
		t.Run(kind+" with no id", func(t *testing.T) {
			platform := hardwarePlatform(t, kind)
			run := hardwareRun(t, kind, platform,
				map[string]tftypes.Value{"id": tftypes.NewValue(tftypes.String, nil)}, nil)
			containsAll(t, "validation", strings.Join(run.validate(), "\n"), "id")
		})
	}
}

// The cluster's create token says whether a Terraform apply made what the
// plan found: with it the plan passes and says so, and without it the plan
// is refused and says so. An instance group has no tags to carry one, and its
// warning says it passed on its state alone.
func TestAPlanSaysWhereTheObjectCameFrom(t *testing.T) {
	for _, tc := range []struct {
		kind   string
		tags   map[string]any
		refuse bool
		want   string
	}{
		{"cluster", map[string]any{createTokenTag(): "abc"}, false, "carries this provider's create token"},
		{"cluster", map[string]any{}, true, "carries no create token"},
		{"instance group", nil, false, "passes on its state alone"},
	} {
		platform := hardwarePlatform(t, tc.kind)
		if tc.tags != nil {
			platform.body["tags"] = tc.tags
		}
		platform.set("creating")
		run := hardwareRun(t, tc.kind, platform, nil, nil)
		planned, errs := run.replanTainted()
		said := strings.Join(planned.warnings, "\n")
		if tc.refuse {
			said = strings.Join(errs, "\n")
		} else if len(errs) > 0 {
			t.Errorf("the %s with tags %v was refused: %v", tc.kind, tc.tags, errs)
		}
		containsAll(t, tc.kind+"'s plan", said, tc.want)
	}
}

// Every state a tainted object can be in passes the plan that replaces it,
// since that's the plan `terraform destroy` refreshes with, and the warning
// says what applying it does in that state. A cluster without this
// provider's create token is refused in every one of them.
func TestAPlanPassesATaintedCreateInEveryState(t *testing.T) {
	for _, state := range []struct{ state, says string }{
		{"creating", "is still being created"},
		{"updating", "is still being updated"},
		{"active", "already exists"},
		{"failed", "as `failed`"},
	} {
		for _, tc := range []struct {
			kind   string
			tags   map[string]any
			refuse bool
		}{
			{"cluster", map[string]any{createTokenTag(): "abc"}, false},
			{"cluster", map[string]any{}, true},
			{"instance group", nil, false},
		} {
			t.Run(fmt.Sprintf("%s %s with tags %v", state.state, tc.kind, tc.tags), func(t *testing.T) {
				checkPlanOfTaintedCreate(t, state.state, state.says, tc.kind, tc.tags, tc.refuse)
			})
		}
	}
}

func checkPlanOfTaintedCreate(t *testing.T, state, wantWarning, kind string, tags map[string]any, refuse bool) {
	t.Helper()
	platform := hardwarePlatform(t, kind)
	if tags != nil {
		platform.body["tags"] = tags
	}
	platform.set(state)
	run := hardwareRun(t, kind, platform, nil, nil)
	planned, errs := run.replanTainted()
	if refuse {
		containsAll(t, "the refused plan", strings.Join(errs, "\n"),
			"carries no create token", "Nothing was sent: the plan was refused.",
			"so it's refused too", "terraform untaint <address>\n    terraform destroy",
			"verify its UID", "Skipping refresh can still destroy a held")
		return
	}
	if len(errs) > 0 {
		t.Fatalf("the plan was refused, so a destroy would be too: %v", errs)
	}
	warned := strings.Join(planned.warnings, "\n")
	containsAll(t, "the plan's warning", warned, wantWarning)
	if state != "failed" {
		containsAll(t, "the plan's warning", warned, "terraform untaint <address>\n    terraform apply")
	}
}

// A create the platform failed isn't being built, so the plan that replaces
// it passes, which is the plan a destroy refreshes with too. It warns that
// applying it deletes the failed object first. A failed cluster without this
// provider's create token is still refused: it isn't this configuration's to
// replace.
func TestAPlanPassesAFailedCreate(t *testing.T) {
	for _, tc := range []struct {
		kind   string
		tags   map[string]any
		refuse bool
	}{
		{"cluster", map[string]any{createTokenTag(): "abc"}, false},
		{"cluster", map[string]any{}, true},
		{"instance group", nil, false},
	} {
		platform := hardwarePlatform(t, tc.kind)
		if tc.tags != nil {
			platform.body["tags"] = tc.tags
		}
		platform.set("failed")
		run := hardwareRun(t, tc.kind, platform, nil, nil)
		planned, errs := run.replanTainted()
		switch {
		case tc.refuse:
			containsAll(t, tc.kind+"'s refused plan", strings.Join(errs, "\n"), "already exists", "`failed`")
		case len(errs) > 0:
			t.Errorf("a failed %s with tags %v was refused: %v", tc.kind, tc.tags, errs)
		default:
			containsAll(t, tc.kind+"'s plan warning", strings.Join(planned.warnings, "\n"),
				"Replacement can destroy the held object", "Its delete can fail", "run `terraform destroy` instead")
		}
	}
}

// Terraform drops the warnings of the plan `terraform destroy` refreshes
// with (context_plan.go, destroyPlan), so no text says a destroy shows the
// replacing plan's warning.
func TestNoTextSaysADestroyShowsTheReplacingWarning(t *testing.T) {
	var s resource.SchemaResponse
	(&clusterResource{}).Schema(context.Background(), resource.SchemaRequest{}, &s)
	texts := map[string]string{"the cluster's description": s.Schema.MarkdownDescription}
	for _, state := range []string{"creating", "updating", "active", "failed"} {
		var diags diag.Diagnostics
		existing{kind: "cluster", resourceName: ResourceName(clusterResourceSuffix), id: "c1", state: state,
			tagged: true}.warnReplacing(&diags)
		if len(diags) != 1 {
			t.Fatalf("the %s cluster's plan has %d diagnostics, want its warning", state, len(diags))
		}
		texts["the "+state+" cluster's warning"] = diags[0].Detail()
	}
	for name, text := range texts {
		for _, claim := range []string{"destroy` shows", "shows the warning too"} {
			if strings.Contains(text, claim) {
				t.Errorf("%s says %q:\n%s", name, claim, text)
			}
		}
	}
}

// A resumed wait that stops again is an error, which an update never taints,
// and the object stays `creating` in state for the run after.
func TestAResumedCreateThatStopsAgainKeepsItsPlace(t *testing.T) {
	platform := hardwarePlatform(t, "cluster")
	run := hardwareRun(t, "cluster", platform, nil, map[string]string{"create": "100ms", "update": "100ms"})

	null := tftypes.NewValue(run.obj, nil)
	first := run.apply(context.Background(), null, run.plan(null, nil))
	refreshed, private := run.read(first.state, first.private)
	resume := run.plan(refreshed, private)
	second := run.apply(context.Background(), refreshed, resume)

	containsAll(t, "the error", strings.Join(diagnosticErrors(second.diags), "\n"),
		"is still being created", "still `creating`", "`terraform apply` again", "`timeouts`")
	if !second.state.Equal(refreshed) {
		t.Error("the state moved on an update that failed")
	}
	if n := platform.sent(http.MethodPost, ""); n != 1 {
		t.Errorf("%d creates sent, want one", n)
	}
}

func TestClusterRotatesALegacyPendingReceiptWhenItSettles(t *testing.T) {
	for _, when := range []string{"before planning", "after planning"} {
		t.Run(when, func(t *testing.T) { checkKeptAdoptionRotation(t, when == "before planning") })
	}
}

func checkKeptAdoptionRotation(t *testing.T, settleBeforePlan bool) {
	const token, receipt = "resume-adopted-cluster", "previous-receipt"
	platform := hardwarePlatform(t, "cluster")
	platform.set("creating")
	platform.body["tags"] = map[string]any{createTokenTag(): token, derivedOwnershipTag: receipt}
	server := (claimAccessCase{}).server(t, platform.handler())
	k := pendingKinds()["cluster"]
	set := k.plan(t, k.build(&Meta{}))
	set[createTokenAttribute] = str(token)
	set[onCreateTimeoutAttribute] = str(createTimeoutKeeps)
	set[adoptOnlyAttribute] = tftypes.NewValue(tftypes.Bool, true)
	run := newProtocolRun(t, server.URL, clusterResourceSuffix, set, map[string]string{"create": "1s", "update": "5s"})
	held, proof := importProtocolCluster(t, run, "test/elsewhere/c1")
	adopted := run.apply(t.Context(), held, run.plan(held, proof))
	if errs := diagnosticErrors(adopted.diags); len(errs) != 0 {
		t.Fatalf("the adoption failed: %v", errs)
	}
	if got := stateOf(t, adopted.state); got != "creating" {
		t.Fatalf("adopted state = %q, want creating", got)
	}
	if writes := platform.sent(http.MethodPatch, ""); writes != 0 {
		t.Fatalf("sent %d receipt writes while the cluster was creating", writes)
	}
	privateKeys := map[string][]byte{}
	if err := json.Unmarshal(adopted.private, &privateKeys); err != nil {
		t.Fatal(err)
	}
	rotation := clusterReceiptRotation{Receipt: "rotated-receipt", TagDigest: tokenDigest(token)}
	if diags := clusterReceiptRotationKey.set(t.Context(), memPrivate(privateKeys), rotation); diags.HasError() {
		t.Fatal(diags)
	}
	rawPrivate, err := json.Marshal(privateKeys)
	if err != nil {
		t.Fatal(err)
	}
	adopted.private = rawPrivate
	run.config = withValues(t, run.config, map[string]tftypes.Value{adoptOnlyAttribute: tftypes.NewValue(tftypes.Bool, false)})
	if settleBeforePlan {
		platform.settle()
	}
	refreshed, private := run.read(adopted.state, adopted.private)
	resume := run.plan(refreshed, private)
	if resume.state.Equal(refreshed) {
		t.Fatal("the plan has no update to rotate the pending receipt")
	}
	var planValues map[string]tftypes.Value
	if err := resume.state.As(&planValues); err != nil {
		t.Fatal(err)
	}
	if digest := planValues["create_receipt_digest"]; digest.IsKnown() {
		t.Fatalf("the rotation plans a known digest: %v", digest)
	}
	platform.settle()
	settled := run.apply(t.Context(), refreshed, resume)
	if errs := diagnosticErrors(settled.diags); len(errs) != 0 || stateOf(t, settled.state) != "active" {
		t.Fatalf("the resumed apply did not record an active cluster: %v", errs)
	}
	conforms(t, resume.state, settled.state)
	if got, ok := platformReceipt(platform); !ok || got == "" || got == nil || got == receipt {
		t.Errorf("the resumed apply did not rotate the previous receipt: %v", got)
	}
	if writes := platform.sent(http.MethodPatch, ""); writes != 1 {
		t.Errorf("sent %d receipt writes, want one", writes)
	}
}

func platformReceipt(platform *slowPlatform) (any, bool) {
	platform.mu.Lock()
	defer platform.mu.Unlock()
	tags, ok := platform.body["tags"].(map[string]any)
	return tags[derivedOwnershipTag], ok
}

// A cluster's resumed update says what it waited for: a cluster last read
// `creating` to finish creating, and one last read `failed` to come back from
// `failed`.
func TestAResumedClusterWaitSaysWhatItWaitedFor(t *testing.T) {
	const creating, failed = "for the cluster to finish creating", "for the cluster to come back from `failed`"
	for _, tc := range []struct{ last, says, not string }{
		{"creating", creating, failed},
		{"failed", failed, creating},
	} {
		t.Run(tc.last, func(t *testing.T) {
			platform := hardwarePlatform(t, "cluster")
			run := hardwareRun(t, "cluster", platform, nil, map[string]string{"create": "100ms", "update": "100ms"})

			null := tftypes.NewValue(run.obj, nil)
			first := run.apply(context.Background(), null, run.plan(null, nil))
			platform.set(tc.last)
			refreshed, private := run.read(first.state, first.private)
			if got := stateOf(t, refreshed); got != tc.last {
				t.Fatalf("the refresh read %q, want %q", got, tc.last)
			}
			resume := run.plan(refreshed, private)
			if resume.state.Equal(refreshed) {
				t.Fatal("the plan has no changes, so nothing waits for the cluster")
			}
			second := run.apply(context.Background(), refreshed, resume)
			errs := strings.Join(diagnosticErrors(second.diags), "\n")
			if errs == "" {
				t.Fatal("the resumed wait passed on a cluster that never settled")
			}
			containsAll(t, "the error", errs, tc.says)
			if strings.Contains(errs, tc.not) {
				t.Errorf("the error says %q:\n%s", tc.not, errs)
			}
		})
	}
}

// A destroy whose wait times out leaves the object in state and says the
// next destroy picks the delete up. That destroy reads it `deleting`, sends no
// second DELETE, and finishes once the platform reaps it.
func TestADeleteThatStopsWaitingResumesOnTheNextDestroy(t *testing.T) {
	for kind, hw := range hardwareKinds {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				k := pendingKinds()[kind]
				platform := hardwarePlatform(t, kind)
				var reapAt atomic.Int64
				path := "/" + hw.id
				platform.answer = func(r *http.Request, _ map[string]any) {
					if r.Method == http.MethodPost {
						platform.settle()
						return
					}
					if threshold := reapAt.Load(); threshold > 0 && r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, path) &&
						int64(platform.sent(http.MethodGet, path)) >= threshold {
						platform.reap()
					}
				}
				configured := &protocolHandlerProvider{
					aiProvider: &aiProvider{version: "test", lookupEnv: envMap(saEnv(nil))},
					handler:    platform.handler(),
					t:          t,
				}
				run := newProtocolRunWithProvider(t, "http://127.0.0.1", hw.suffix, k.plan(t, k.build(&Meta{})),
					map[string]string{"delete": "100ms"}, configured)
				null := tftypes.NewValue(run.obj, nil)
				created := run.apply(context.Background(), null, run.plan(null, nil))
				if errs := diagnosticErrors(created.diags); len(errs) > 0 {
					t.Fatalf("create: %v", errs)
				}

				first := run.destroy(created.state, created.private)
				errs := strings.Join(diagnosticErrors(first.diags), "\n")
				for _, want := range []string{"did not finish deleting", "still `deleting`", "still be running",
					"Next: run `terraform destroy` again.", "sending another", "`timeouts`"} {
					if !strings.Contains(errs, want) {
						t.Errorf("the error does not say %q:\n%s", want, errs)
					}
				}

				// The platform reaps it while the second destroy waits.
				reapAt.Store(int64(platform.sent(http.MethodGet, path) + 2))
				second := run.destroy(created.state, created.private)
				if errs := diagnosticErrors(second.diags); len(errs) > 0 {
					t.Fatalf("the second destroy failed: %v", errs)
				}
				if !second.state.IsNull() {
					t.Error("the object is still in state after the second destroy")
				}
				if n := platform.sent(http.MethodDelete, ""); n != 1 {
					t.Errorf("%d deletes sent, want one", n)
				}
			})
		})
	}
}

// protocolHandlerProvider keeps provider configuration and the protocol path
// in the test while serving its HTTP requests inside the virtual clock.
type protocolHandlerProvider struct {
	*aiProvider
	handler http.Handler
	t       *testing.T
}

func (p *protocolHandlerProvider) Configure(ctx context.Context, req provider.ConfigureRequest, resp *provider.ConfigureResponse) {
	p.aiProvider.Configure(ctx, req, resp)
	if !resp.Diagnostics.HasError() {
		meta, ok := resp.ResourceData.(*Meta)
		if !ok || meta == nil {
			p.t.Fatalf("provider configuration returned %T, want *Meta", resp.ResourceData)
		}
		meta.Client = testHandlerClient(p.t, p.handler)
		meta.Wait.OwnedVPCWindow = 0
	}
}

// resumableKinds are the kinds whose create a later apply resumes, by resource
// suffix. The VPC security group binding creates nothing, so it has nothing to
// resume: its create writes the binding again.
var resumableKinds = map[string]string{
	"cluster": clusterResourceSuffix, "instance group": instanceGroupResourceSuffix,
	"file store": fileStoreResourceSuffix, "network": networkResourceSuffix,
	"subnet": subnetResourceSuffix, "security group": securityGroupResourceSuffix,
	"VPC peering": vpcPeeringResourceSuffix,
}

// resumableRun is a create of kind against a platform that keeps it
// `creating`, with a create timeout short enough to stop the first apply.
func resumableRun(t *testing.T, kind string) (*slowPlatform, *protocolRun) {
	t.Helper()
	return resumableRunWithTimeouts(t, kind, map[string]string{"create": "100ms", "update": "100ms"})
}

func resumableRunWithTimeouts(t *testing.T, kind string, timeouts map[string]string) (*slowPlatform, *protocolRun) {
	t.Helper()
	k := pendingKinds()[kind]
	body := maps.Clone(k.body)
	if hw, ok := hardwareKinds[kind]; ok {
		body["nodePools"] = hw.pools
	}
	if kind == "network" {
		// What a read of a settled network carries, which the plan holds a
		// refresh to.
		body["dhcpEnabled"], body["vlan"] = false, map[string]any{"id": "100"}
	}
	set := k.plan(t, k.build(&Meta{}))
	var id string
	if err := set[k.idAttr].As(&id); err != nil {
		t.Fatal(err)
	}
	platform := &slowPlatform{t: t, id: id, body: body}
	return platform, newProtocolRun(t, platform.serve().URL, resumableKinds[kind], set, timeouts)
}

const (
	networkRecoveryTestToken  = "network-recovery-token"
	networkRecoveryTestOldUID = "00000000-0000-4000-8000-00000000000b"
	networkRecoveryTestNewUID = "00000000-0000-4000-8000-00000000000c"
)

func TestNetworkRecoveryWaitsForDeletingObject(t *testing.T) {
	t.Run("a deleted object is replaced and the new UID is recorded", checkNetworkDeletingReplacement)
	t.Run("an interrupted deletion wait sends nothing and leaves state empty", checkNetworkDeletingInterruption)
}

func newNetworkDeletingRecoveryRun(t *testing.T) (*slowPlatform, *protocolRun, protoPlan, tftypes.Value) {
	t.Helper()
	platform, run := resumableRunWithTimeouts(t, "network", nil)
	var values map[string]tftypes.Value
	if err := run.config.As(&values); err != nil {
		t.Fatal(err)
	}
	values[createTokenAttribute] = tftypes.NewValue(tftypes.String, networkRecoveryTestToken)
	run.config = tftypes.NewValue(run.obj, values)
	null := tftypes.NewValue(run.obj, nil)
	planned := run.plan(null, nil)
	platform.body["tags"] = map[string]any{createTokenTag(): networkRecoveryTestToken}
	platform.body["uid"] = networkRecoveryTestOldUID
	platform.set("deleting")
	platform.mu.Lock()
	platform.requests = nil
	platform.mu.Unlock()
	return platform, run, planned, null
}

func checkNetworkDeletingReplacement(t *testing.T) {
	platform, run, planned, null := newNetworkDeletingRecoveryRun(t)
	platform.setAnswer(func(r *http.Request, body map[string]any) {
		switch {
		case r.Method == http.MethodGet && body["state"] == "deleting":
			platform.reap()
		case r.Method == http.MethodPost:
			platform.mu.Lock()
			platform.body["uid"] = networkRecoveryTestNewUID
			platform.state = "active"
			platform.mu.Unlock()
			body["uid"], body["state"] = networkRecoveryTestNewUID, "active"
		}
	})
	got := run.apply(context.Background(), null, planned)
	if errs := diagnosticErrors(got.diags); len(errs) > 0 {
		t.Fatalf("the replacement create failed: %v", errs)
	}
	if n := platform.sent(http.MethodPost, ""); n != 1 {
		t.Errorf("creates sent = %d, want one after the old object disappeared", n)
	}
	checkNetworkDeletingRequestOrder(t, platform)
	if uid := protocolPrivateUID(t, got.private); uid != networkRecoveryTestNewUID {
		t.Errorf("recorded UID = %q, want the replacement %q", uid, networkRecoveryTestNewUID)
	}
}

func checkNetworkDeletingRequestOrder(t *testing.T, platform *slowPlatform) {
	t.Helper()
	platform.mu.Lock()
	requests := append([]string(nil), platform.requests...)
	platform.mu.Unlock()
	if len(requests) < 3 || !strings.HasPrefix(requests[0], "GET ") ||
		!strings.HasPrefix(requests[1], "GET ") || !strings.HasPrefix(requests[2], "POST ") {
		t.Errorf("request order = %v, want the recovery read, a 404 read, then POST", requests)
	}
}

func protocolPrivateUID(t *testing.T, raw []byte) string {
	t.Helper()
	var private map[string]json.RawMessage
	if err := json.Unmarshal(raw, &private); err != nil {
		t.Fatalf("decode private state: %v", err)
	}
	var encoded []byte
	if err := json.Unmarshal(private["uid"], &encoded); err != nil {
		t.Fatalf("decode private UID value: %v", err)
	}
	var uid string
	if err := json.Unmarshal(encoded, &uid); err != nil {
		t.Fatalf("decode recorded UID: %v", err)
	}
	return uid
}

func checkNetworkDeletingInterruption(t *testing.T) {
	platform, run, planned, null := newNetworkDeletingRecoveryRun(t)
	// Let recovery identify the deleting object before interrupting its wait.
	got := interruptApplyAfterReads(run, platform, null, planned, 1)
	if n := platform.sent(http.MethodPost, ""); n != 0 {
		t.Errorf("creates sent = %d, want none while the old object is deleting", n)
	}
	if !got.state.IsNull() {
		t.Errorf("state = %v, want null while no replacement was created", got.state)
	}
	containsAll(t, "the deletion wait error", strings.Join(diagnosticErrors(got.diags), "\n"),
		"did not finish deleting", "still be running")
}

// What holds for the hardware holds for every kind that waits on a create:
// the interrupted wait keeps the row untainted, and the next plan is an update
// that finishes the same object without a second create.
func TestEveryKindThatWaitsResumesItsCreate(t *testing.T) {
	for kind := range resumableKinds {
		t.Run(kind, func(t *testing.T) {
			checkResumedCreate(t, kind)
		})
	}
}

func checkResumedCreate(t *testing.T, kind string) {
	t.Helper()
	platform, run := resumableRunWithTimeouts(t, kind, nil)
	first := interruptedCreate(run, platform)
	if !keptInterrupt(first.diags) {
		t.Fatalf("the interrupted create wasn't kept untainted: %v", diagnosticErrors(first.diags))
	}
	if first.state.IsNull() {
		t.Fatal("nothing went to state, so the next run can't find the object")
	}

	// The untainted row keeps the original proof.
	refreshed, proof := run.read(first.state, first.private)
	resume := run.plan(refreshed, proof)
	if len(resume.replace) > 0 {
		t.Fatalf("the plan replaces the %s over %v", kind, resume.replace)
	}
	if resume.state.Equal(refreshed) {
		t.Fatal("the plan has no changes, so nothing waits for the create")
	}
	platform.settle()
	second := run.apply(context.Background(), refreshed, resume)
	if errs := diagnosticErrors(second.diags); len(errs) > 0 {
		t.Fatalf("the resumed apply failed: %v", errs)
	}
	conforms(t, resume.state, second.state)
	if got := stateOf(t, second.state); got != "active" {
		t.Errorf("state after the resumed apply = %q, want active", got)
	}
	if n := platform.sent(http.MethodPost, ""); n != 1 {
		t.Errorf("%d creates sent, want one", n)
	}
}

// A resumed create whose wait stops on something other than the platform's
// lifecycle answer, such as a 403 on the poll, didn't fail: every kind says it
// couldn't finish waiting and to plan again, never that the create failed or
// to run `-replace`.
func TestEveryKindSaysAResumedWaitThatLostThePlatformCouldNotFinish(t *testing.T) {
	for kind := range resumableKinds {
		t.Run(kind, func(t *testing.T) {
			platform, run := resumableRunWithTimeouts(t, kind, nil)
			first := interruptedCreate(run, platform)
			refreshed, proof := run.read(first.state, first.private)
			resume := run.plan(refreshed, proof)
			platform.refuseRead()
			second := run.apply(context.Background(), refreshed, resume)
			text := strings.Join(strings.Fields(strings.Join(diagnosticErrors(second.diags), "\n")), " ")
			containsAll(t, "the resumed apply", text, "Could not finish waiting for the "+kind+"'s create", "Plan again with the same configuration")
			for _, never := range []string{"create failed", "-replace"} {
				if strings.Contains(text, never) {
					t.Errorf("the resumed apply says %q:\n%s", never, text)
				}
			}
		})
	}
}

// A file store found `deleting` has nothing left to detach and nothing to
// send: the destroy waits for that delete, and when the wait stops again it
// says so with the next command.
func TestAFileStoreAlreadyDeletingIsWaitedOut(t *testing.T) {
	platform := &slowPlatform{t: t, id: "fs1", body: fileStoreBody("deleting")}
	platform.set("deleting")
	server := platform.serve()
	r := withMeta(&fileStoreResource{}, testClusterMeta(t, server.URL, 100*time.Millisecond))
	raw, s := testValue(t, r, fileStorePlan(nil))
	st := tfsdk.State{Raw: raw, Schema: s.Schema}
	resp := resource.DeleteResponse{State: st}
	r.Delete(context.Background(), resource.DeleteRequest{State: st}, &resp)

	text := detailOf(resp.Diagnostics)
	for _, want := range []string{"did not finish deleting", "still `deleting`", "Next: run `terraform destroy` again."} {
		if !strings.Contains(text, want) {
			t.Errorf("the error does not say %q:\n%s", want, text)
		}
	}
	for _, method := range []string{http.MethodDelete, http.MethodPatch} {
		if n := platform.sent(method, ""); n != 0 {
			t.Errorf("%d %s sent to a store already deleting, want none", n, method)
		}
	}
}

// A delete the platform ended gives the way out in order: destroy again, then
// report it and stop managing it with a removed block, never an edit to state.
// A delete still running keeps its own advice.
func TestADeleteThePlatformEndedSaysWhatNext(t *testing.T) {
	var refused diag.Diagnostics
	addDeleteWaitError(&refused, "cluster", ResourceName(clusterResourceSuffix), "The cluster did not finish deleting",
		platformRefusal{"the platform reports the cluster as failed: reason INTERNAL"})
	detail := refused.Errors()[0].Detail()
	for _, want := range []string{"Next: run `terraform destroy` again, which asks the platform to delete it again.", "removed {", "destroy = false", ResourceName(clusterResourceSuffix) + ".example"} {
		if !strings.Contains(detail, want) {
			t.Errorf("the advice doesn't say %q:\n%s", want, detail)
		}
	}
	if strings.Contains(detail, "state rm") {
		t.Errorf("the advice sends the reader to edit state:\n%s", detail)
	}

	var running diag.Diagnostics
	addDeleteWaitError(&running, "cluster", ResourceName(clusterResourceSuffix), "The cluster did not finish deleting",
		fmt.Errorf("%w: %w", errWaitTimeout, provisionalFailure{err: platformRefusal{"failed"}}))
	d := running.Errors()[0].Detail()
	if !strings.Contains(d, "Next: run `terraform destroy` again.") {
		t.Errorf("a delete still running doesn't say how to retry it:\n%s", d)
	}
	if strings.Contains(d, deleteRefusedAdvice) {
		t.Errorf("a delete still running got the advice for one the platform ended:\n%s", d)
	}
	// Raising the timeout and applying can't help a tainted resource, whose
	// replacement destroys with the old timeout, so the advice says so.
	const timeoutAdvice = " If a delete routinely takes this long, raise `delete` in the resource's `timeouts` block and apply before destroying, " +
		"since a destroy reads its timeout from state. That doesn't work for a tainted cluster: apply replaces it, " +
		"and the destroy half of that replacement still reads the old timeout. " +
		"Nor does it work while the platform deletes a cluster that never finished creating: that apply is refused, " +
		"so run `terraform destroy` again instead."
	const taintedRetry = "For a tainted cluster, run the same command again, using a fresh plan if you applied a saved plan."
	if got := raiseDeleteTimeoutAdvice("a delete", "cluster"); got != timeoutAdvice {
		t.Errorf("the exact timeout advice doesn't cover a tainted resource:\n got: %q\nwant: %q", got, timeoutAdvice)
	}
	if !strings.Contains(strings.Join(strings.Fields(d), " "), strings.TrimSpace(timeoutAdvice)+" "+taintedRetry) {
		t.Errorf("the timeout advice doesn't cover destroy, replacement, removal and taint:\n%s", d)
	}
}

func TestADeleteInterruptedWhileThePlatformDeletesSaysWhatNext(t *testing.T) {
	var diags diag.Diagnostics
	addDeleteWaitError(&diags, "subnet", ResourceName(subnetResourceSuffix), "The subnet did not finish deleting",
		stoppedWaiting{what: "the subnet to finish deleting", interrupted: true})
	detail := diags.Errors()[0].Detail()
	if got := strings.Count(detail, "Next: run `terraform destroy` again."); got != 1 {
		t.Errorf("the retry advice appears %d times, want once:\n%s", got, detail)
	}
	if !strings.Contains(detail, "It reads the subnet first") {
		t.Errorf("the retry advice does not explain the first read:\n%s", detail)
	}
	if strings.Contains(detail, "raise `delete`") || strings.Contains(detail, "routinely takes this long") {
		t.Errorf("an interrupted delete wait carries timeout advice:\n%s", detail)
	}
}

// A stopped create wait keeps its row untainted only for a create that
// verified its UID, and only when the run was interrupted or
// `on_create_timeout` is `keep`. Anything else returns the error that taints.
func TestAStoppedCreateIsKeptOnlyWithAVerifiedUID(t *testing.T) {
	t.Parallel()
	timeout := stoppedWaiting{what: "the network", last: creatingState}
	interrupt := timeout
	interrupt.interrupted = true
	failing := interrupt
	failing.failing = errors.New("the platform reports it failed")
	for _, tc := range []struct {
		name string
		err  error
		uid  string
		keep bool
		kept bool
	}{
		{name: "interrupted", err: interrupt, uid: "held", kept: true},
		{name: "interrupted without a UID", err: interrupt},
		{name: "interrupted while failing", err: failing, uid: "held"},
		{name: "timed out", err: timeout, uid: "held"},
		{name: "timed out under keep", err: timeout, uid: "held", keep: true, kept: true},
		{name: "timed out under keep without a UID", err: timeout, keep: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var diags diag.Diagnostics
			failed := false
			_, ok := finishCreateWait(tc.err, createStop{kind: "network", resourceName: "k0rdent_network", uid: tc.uid, keep: tc.keep},
				func(error) { failed = true; diags.AddError("failed", "") }, createWaitReadback[struct{}]{}, &diags)
			if ok {
				t.Fatal("a stopped wait reported the create finished")
			}
			if diags.HasError() == tc.kept {
				t.Fatalf("kept = %t, want %t: %v", !diags.HasError(), tc.kept, diags)
			}
			if !tc.kept && !failed && !strings.Contains(diagText(diags), "marks it tainted") {
				t.Errorf("the error doesn't say the row is tainted: %s", diagText(diags))
			}
			if tc.kept && !strings.Contains(diagText(diags), "State records it untainted") {
				t.Errorf("the warning doesn't say the row is untainted: %s", diagText(diags))
			}
		})
	}
}
