package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/fake"
)

type inProcessGroupProvider struct {
	*aiProvider
	meta *Meta
}

func (p inProcessGroupProvider) Configure(_ context.Context, _ provider.ConfigureRequest, resp *provider.ConfigureResponse) {
	resp.ResourceData = p.meta
}

func TestInstanceGroupGrowthRecoveryThroughProtocol(t *testing.T) {
	ctx := t.Context()
	f, err := fake.New(fake.Options{})
	if err != nil {
		t.Fatal(err)
	}
	wireState := &growthProtocolTransport{fake: f}
	wire := retryTransportFunc(func(req *http.Request) (*http.Response, error) {
		return wireState.roundTrip(t, req)
	})
	id, secret := f.ServiceAccount()
	client, err := k0rdent.New(f.Endpoint(), k0rdent.WithTransport(wire), k0rdent.WithCredential(k0rdent.NewServiceAccountCredential(id, secret, nil)))
	if err != nil {
		t.Fatal(err)
	}
	meta := &Meta{Client: client, Endpoint: f.Endpoint(), Region: "us-texas-1", Project: "demo", Wait: waitConfig{Interval: time.Millisecond, Timeout: time.Second}}
	p := inProcessGroupProvider{aiProvider: &aiProvider{}, meta: meta}
	pool := tftypes.Object{AttributeTypes: map[string]tftypes.Type{"size": tftypes.Number}}
	group := func(size int) *protocolRun {
		counts := map[string]tftypes.Value{"gpu-workers": tftypes.NewValue(pool, map[string]tftypes.Value{"size": tftypes.NewValue(tftypes.Number, size)})}
		return newProtocolRunWithProvider(t, f.Endpoint(), instanceGroupResourceSuffix, map[string]tftypes.Value{
			"id": str("growth-recovery"), "cluster_type": str(testHeadRef),
			"display_name": str("fake-scale-partial-timeout"),
			"node_pool":    tftypes.NewValue(tftypes.Map{ElementType: pool}, counts),
		}, nil, p)
	}
	setup := group(1)
	empty := tftypes.NewValue(setup.obj, nil)
	initial := setup.apply(ctx, empty, setup.plan(empty, nil))
	if errs := diagnosticErrors(initial.diags); len(errs) != 0 {
		t.Fatalf("create: %v", errs)
	}

	grow := group(3)
	first := grow.apply(ctx, initial.state, grow.plan(initial.state, initial.private))
	if errs := diagnosticErrors(first.diags); len(errs) != 1 || !strings.Contains(errs[0], "TIMEOUT") {
		t.Fatalf("partial growth: %v", errs)
	}
	wireState.competing = true
	refused := grow.apply(ctx, first.state, grow.plan(first.state, first.private))
	if errs := diagnosticErrors(refused.diags); len(errs) != 1 || !slices.Equal(wireState.sizes, []int{3}) {
		t.Fatalf("competing growth: requests %v, diagnostics %v", wireState.sizes, errs)
	}
	wireState.competing, wireState.interrupt = false, true
	corrected := grow.apply(ctx, first.state, grow.plan(first.state, first.private))
	if errs := diagnosticErrors(corrected.diags); len(errs) == 0 || !slices.Equal(wireState.sizes, []int{3, 2}) {
		t.Fatalf("correction followed by a failed read: requests %v, diagnostics %v", wireState.sizes, errs)
	}
	wireState.interrupt, wireState.blocked = false, false
	retryPlan := grow.plan(corrected.state, corrected.private)
	recovered := grow.apply(ctx, corrected.state, retryPlan)
	if errs := diagnosticErrors(recovered.diags); len(errs) != 0 || !slices.Equal(wireState.sizes, []int{3, 2, 3}) {
		t.Fatalf("retry from retained state: requests %v, diagnostics %v", wireState.sizes, errs)
	}
	conforms(t, retryPlan.state, recovered.state)
	got, _ := grow.read(recovered.state, recovered.private)
	conforms(t, retryPlan.state, got)
}

type growthProtocolTransport struct {
	fake                          *fake.Transport
	sizes                         []int
	interrupt, blocked, competing bool
}

func (f *growthProtocolTransport) roundTrip(t *testing.T, req *http.Request) (*http.Response, error) {
	const groupPath = "/compute/instance-groups/growth-recovery"
	switch {
	case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, groupPath) && f.blocked:
		w := httptest.NewRecorder()
		writeTestError(t, w, http.StatusForbidden, "interrupted after correction")
		return w.Result(), nil
	case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, groupPath) && f.competing:
		return f.readCompetingGrowth(t, req)
	case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, groupPath+"/scale"):
		size, err := readProtocolScaleSize(t, req)
		if err != nil {
			return nil, err
		}
		f.sizes = append(f.sizes, size)
		answer, err := f.fake.RoundTrip(req)
		f.blocked = f.interrupt && err == nil && answer.StatusCode == http.StatusOK
		return answer, err
	default:
		return f.fake.RoundTrip(req)
	}
}

func (f *growthProtocolTransport) readCompetingGrowth(t *testing.T, req *http.Request) (*http.Response, error) {
	response, err := f.fake.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	var group map[string]any
	if err := json.NewDecoder(response.Body).Decode(&group); err != nil {
		return nil, err
	}
	group["executionId"] = "competing"
	w := httptest.NewRecorder()
	writeTestJSON(t, w, response.StatusCode, group)
	return w.Result(), nil
}

func readProtocolScaleSize(t *testing.T, req *http.Request) (int, error) {
	t.Helper()
	raw, err := io.ReadAll(req.Body)
	if err != nil {
		return 0, err
	}
	_ = req.Body.Close()
	req.Body = io.NopCloser(bytes.NewReader(raw))
	var body struct{ NodePools []struct{ Size int } }
	if err := json.Unmarshal(raw, &body); err != nil || len(body.NodePools) != 1 {
		t.Fatalf("scale: %s, %v", raw, err)
	}
	return body.NodePools[0].Size, nil
}

func TestInstanceGroupNamedShrinkThroughProtocol(t *testing.T) {
	testInstanceGroupNamedShrink(t, "")
}

func TestReReviewNamedShrinkRetryWhileUpdating(t *testing.T) {
	testInstanceGroupNamedShrink(t, "lost response while updating")
}

func TestReviewB1ReleasedNameKeepsReplacement(t *testing.T) {
	testInstanceGroupNamedShrink(t, "stale")
}

func TestReviewH1RetryVerifiesNamedShrink(t *testing.T) {
	for _, scenario := range []string{"lagging membership", "changed peer"} {
		t.Run(scenario, func(t *testing.T) { testInstanceGroupNamedShrink(t, scenario) })
	}
}

func testInstanceGroupNamedShrink(t *testing.T, scenario string) {
	t.Helper()
	f := newNamedShrinkPlatform(scenario)
	wire := retryTransportFunc(func(req *http.Request) (*http.Response, error) {
		return f.roundTrip(t, req)
	})
	client, err := k0rdent.New(namedShrinkProtocolEndpoint, k0rdent.WithTransport(wire))
	if err != nil {
		t.Fatal(err)
	}
	meta := &Meta{Client: client, Region: "test", Project: "test", Wait: waitConfig{Interval: time.Millisecond, Timeout: time.Second}}
	p := inProcessGroupProvider{aiProvider: &aiProvider{}, meta: meta}
	run := func(size int, names ...string) *protocolRun {
		return newProtocolRunWithProvider(t, namedShrinkProtocolEndpoint, instanceGroupResourceSuffix, namedShrinkProtocolConfig(size, names...), nil, p)
	}
	prior, shrink, plan := planNamedShrinkTest(t, run)
	refused := shrink.apply(t.Context(), prior, plan)
	if errs := diagnosticErrors(refused.diags); len(errs) == 0 || f.calls != 0 || !strings.Contains(errs[0], "changed identity, owner") {
		t.Fatalf("competing host owner: %d calls, %v", f.calls, errs)
	}
	f.badOwner = false
	result := shrink.apply(t.Context(), prior, plan)
	switch scenario {
	case "lost response while updating":
		result = f.retryUpdatingShrink(t, shrink, prior, plan, result)
	case "lagging membership", "changed peer":
		result = f.retryShrinkMembership(t, shrink, prior, plan, result)
	}
	if errs := diagnosticErrors(result.diags); len(errs) != 0 || f.calls != 1 || len(f.hosts) != 2 || f.hosts[namedShrinkFirst] == nil || f.hosts[namedShrinkLast] == nil {
		t.Fatalf("named shrink: %d calls, hosts %v, diagnostics %v", f.calls, f.hosts, errs)
	}
	conforms(t, plan.state, result.state)
	if scenario == "stale" {
		assertStaleReleasePlan(t, p, run, result)
	}
}

func namedShrinkProtocolConfig(size int, names ...string) map[string]tftypes.Value {
	pool := tftypes.Object{AttributeTypes: map[string]tftypes.Type{"size": tftypes.Number}}
	out := opsGroup("active")
	delete(out, "ssh_access")
	out["uid"] = str(identityHeld)
	out["node_pool"] = tftypes.NewValue(tftypes.Map{ElementType: pool},
		map[string]tftypes.Value{"hosts": tftypes.NewValue(pool, map[string]tftypes.Value{"size": tftypes.NewValue(tftypes.Number, size)})})
	if len(names) != 0 {
		set := tftypes.Set{ElementType: tftypes.String}
		values := make([]tftypes.Value, 0, len(names))
		for _, name := range names {
			values = append(values, str(name))
		}
		out["release_instances"] = tftypes.NewValue(tftypes.Map{ElementType: set},
			map[string]tftypes.Value{"hosts": tftypes.NewValue(set, values)})
	}
	return out
}

func planNamedShrinkTest(t *testing.T, run func(int, ...string) *protocolRun) (tftypes.Value, *protocolRun, protoPlan) {
	t.Helper()
	initial := run(3)
	prior, private := initial.read(initial.config, nil)
	countOnly := run(2)
	if _, errs := countOnly.tryPlan(prior, private); len(errs) != 1 || !strings.Contains(errs[0], "Changing `node_pool` would replace") {
		t.Fatalf("count-only shrink was not guarded: %v", errs)
	}
	shrink := run(2, namedShrinkNamed, namedShrinkAbsent)
	plan := shrink.plan(prior, private)
	if got := strings.Join(plan.warnings, "\n"); !strings.Contains(got, namedShrinkNamed) || strings.Contains(got, namedShrinkAbsent) {
		t.Fatalf("release plan must show only the present host: %s", got)
	}
	if len(plan.replace) != 0 {
		t.Fatalf("named shrink requires replacement: %v", plan.replace)
	}
	return prior, shrink, plan
}

func (f *namedShrinkPlatform) retryUpdatingShrink(t *testing.T, shrink *protocolRun, prior tftypes.Value, plan protoPlan, applied applied) applied {
	t.Helper()
	if errs := diagnosticErrors(applied.diags); len(errs) == 0 || f.calls != 1 || f.updatingReads != 4 {
		t.Fatalf("first release: writes %d, updating reads %d, errors %v", f.calls, f.updatingReads, errs)
	}
	plan.private = applied.private
	applied = shrink.apply(t.Context(), prior, plan)
	if errs := diagnosticErrors(applied.diags); len(errs) != 0 || f.updatingReads != 0 || f.goneReads != 1 {
		t.Fatalf("retry must wait then verify release: writes %d, remaining updating reads %d, gone reads %d, errors %v", f.calls, f.updatingReads, f.goneReads, errs)
	}
	return applied
}

func (f *namedShrinkPlatform) retryShrinkMembership(t *testing.T, shrink *protocolRun, prior tftypes.Value, plan protoPlan, applied applied) applied {
	t.Helper()
	if errs := diagnosticErrors(applied.diags); len(errs) == 0 || f.calls != 1 || !f.pendingRemoval {
		t.Fatalf("first apply must lose the read after acceptance: %v, requests %d", errs, f.calls)
	}
	before := f.lists
	if f.scenario == "changed peer" {
		f.refuseChangedShrinkPeer(t, shrink, prior, plan, before)
	}

	applied = shrink.apply(t.Context(), prior, plan)
	if errs := diagnosticErrors(applied.diags); len(errs) != 0 || f.lists-before < 2 || f.goneReads != 1 {
		t.Fatalf("retry must verify membership and 404/410: %v, lists %d, gone reads %d", errs, f.lists-before, f.goneReads)
	}
	return applied
}

func (f *namedShrinkPlatform) refuseChangedShrinkPeer(t *testing.T, shrink *protocolRun, prior tftypes.Value, plan protoPlan, before int) {
	t.Helper()
	peer := f.hosts[namedShrinkFirst]
	replacement := maps.Clone(peer)
	replacement["id"], replacement["uid"], replacement["selfLink"] = namedShrinkAbsent, "20000000-0000-4000-8000-000000000004", namedShrinkHostPath+"/"+namedShrinkAbsent
	delete(f.hosts, namedShrinkFirst)
	f.hosts[namedShrinkAbsent] = replacement
	refused := shrink.apply(t.Context(), prior, plan)
	delete(f.hosts, namedShrinkAbsent)
	f.hosts[namedShrinkFirst] = peer
	if errs := diagnosticErrors(refused.diags); len(errs) == 0 || f.lists <= before || f.calls != 1 {
		t.Fatalf("retry with changed peer: %v, lists %d, writes %d", errs, f.lists-before, f.calls)
	}
}

func assertStaleReleasePlan(t *testing.T, p inProcessGroupProvider, run func(int, ...string) *protocolRun, applied applied) {
	t.Helper()
	unknown := namedShrinkProtocolConfig(1)
	set := tftypes.Set{ElementType: tftypes.String}
	unknown["release_instances"] = tftypes.NewValue(tftypes.Map{ElementType: set},
		map[string]tftypes.Value{"hosts": tftypes.NewValue(set, []tftypes.Value{tftypes.NewValue(tftypes.String, tftypes.UnknownValue)})})
	unknownPlan := newProtocolRunWithProvider(t, namedShrinkProtocolEndpoint, instanceGroupResourceSuffix, unknown, nil, p)
	if _, errs := unknownPlan.tryPlan(applied.state, applied.private); len(errs) != 1 || !strings.Contains(errs[0], "must be known at plan time") {
		t.Fatalf("a host ID unknown at plan time must be refused: %v", errs)
	}
	next := run(1, namedShrinkNamed)
	if _, errs := next.tryPlan(applied.state, applied.private); len(errs) != 1 || !strings.Contains(errs[0], "Changing `node_pool` would replace") {
		t.Fatalf("a previously released host suppressed count-only replacement: %v", errs)
	}
}

const namedShrinkProtocolEndpoint = "https://api.example.test"
const namedShrinkGroupPath = "/v1/regions/test/projects/test/compute/instance-groups/pig"
const namedShrinkHostPath = "/v1/regions/test/projects/test/compute/instances"
const namedShrinkFirst = "inst-20000000000040008000000000000001"
const namedShrinkNamed = "inst-20000000000040008000000000000002"
const namedShrinkLast = "inst-20000000000040008000000000000003"
const namedShrinkAbsent = "inst-20000000000040008000000000000004"

type namedShrinkPlatform struct {
	scenario string
	hosts    map[string]map[string]any

	calls, lists, goneReads, updatingReads int
	lostRead, pendingRemoval, badOwner     bool
}

func newNamedShrinkPlatform(scenario string) *namedShrinkPlatform {
	hosts := map[string]map[string]any{}
	for i, id := range []string{namedShrinkFirst, namedShrinkNamed, namedShrinkLast} {
		hosts[id] = map[string]any{
			"id": id, "uid": fmt.Sprintf("20000000-0000-4000-8000-%012d", i+1),
			"instanceGroupId": "pig", "instanceGroupUuid": identityHeld, "nodePool": "hosts",
			"selfLink": namedShrinkHostPath + "/" + id, "state": "not_provisioned",
		}
	}
	return &namedShrinkPlatform{scenario: scenario, hosts: hosts, badOwner: true}
}

func namedShrinkGroup(count int, state string) map[string]any {
	body := deletingGroupBody(state)
	body["nodePools"] = []any{map[string]any{"nodePool": "hosts", "desiredCount": count, "readyCount": count, "notReadyCount": 0}}
	return body
}

func (f *namedShrinkPlatform) roundTrip(t *testing.T, req *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	switch {
	case req.URL.Path == namedShrinkGroupPath+"/scale" && req.Method == http.MethodPost:
		f.postShrink(t, w, req)
	case req.URL.Path == namedShrinkGroupPath:
		f.readGroup(t, w)
	case req.URL.Path == namedShrinkHostPath:
		f.listHosts(t, w)
	case req.URL.Path == namedShrinkHostPath+"/"+namedShrinkNamed:
		f.readNamedHost(t, w)
	case strings.HasSuffix(req.URL.Path, "/networking/vpcs"):
		writeTestJSON(t, w, http.StatusOK, map[string]any{"items": []any{}})
	default:
		t.Fatalf("unexpected request: %s %s", req.Method, req.URL)
	}
	return w.Result(), nil
}

func (f *namedShrinkPlatform) postShrink(t *testing.T, w *httptest.ResponseRecorder, req *http.Request) {
	var body map[string]json.RawMessage
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil || len(body) != 1 ||
		string(body["instancesToDelete"]) != fmt.Sprintf("[%q]", namedShrinkNamed) {
		t.Fatalf("named shrink payload: %v, %v", body, err)
	}
	f.calls++
	if f.scenario == "lost response while updating" {
		f.pendingRemoval, f.updatingReads = true, 4
		writeTestError(t, w, http.StatusForbidden, "lost shrink response")
		return
	}
	if f.scenario == "lagging membership" || f.scenario == "changed peer" {
		f.lostRead, f.pendingRemoval = true, true
	} else {
		delete(f.hosts, namedShrinkNamed)
	}
	receipt := namedShrinkGroup(2, "updating")
	receipt["executionId"] = "named-removal"
	writeTestJSON(t, w, http.StatusOK, receipt)
}

func (f *namedShrinkPlatform) readGroup(t *testing.T, w *httptest.ResponseRecorder) {
	if f.lostRead {
		f.lostRead = false
		writeTestError(t, w, http.StatusForbidden, "lost settled group read")
		return
	}
	if f.updatingReads > 0 {
		f.updatingReads--
		body := namedShrinkGroup(2, "updating")
		body["executionId"] = "named-removal"
		writeTestJSON(t, w, http.StatusOK, body)
		return
	}
	count := len(f.hosts)
	if f.pendingRemoval {
		count--
	}
	writeTestJSON(t, w, http.StatusOK, namedShrinkGroup(count, "active"))
}

func (f *namedShrinkPlatform) listHosts(t *testing.T, w *httptest.ResponseRecorder) {
	f.lists++
	rows := []map[string]any{}
	for _, row := range f.hosts {
		rows = append(rows, row)
	}
	writeTestJSON(t, w, http.StatusOK, map[string]any{"instances": rows})
	// The first list after the accepted request still shows the host.
	if f.pendingRemoval {
		f.pendingRemoval = false
		delete(f.hosts, namedShrinkNamed)
	}
}

func (f *namedShrinkPlatform) readNamedHost(t *testing.T, w *httptest.ResponseRecorder) {
	row, exists := f.hosts[namedShrinkNamed]
	switch {
	case !exists:
		f.goneReads++
		writeTestError(t, w, http.StatusGone, "released")
	case f.badOwner:
		wrong := maps.Clone(row)
		wrong["instanceGroupUuid"] = "30000000-0000-4000-8000-000000000000"
		writeTestJSON(t, w, http.StatusOK, wrong)
	default:
		writeTestJSON(t, w, http.StatusOK, row)
	}
}

func TestReviewH2GrowthSettledBeforeRetry(t *testing.T) { testInterruptedGroupGrowth(t, "settled") }
func TestReviewH3LostCorrectionResponse(t *testing.T)   { testInterruptedGroupGrowth(t, "correction") }
func TestReviewM1AcceptHeldGrowthCount(t *testing.T)    { testInterruptedGroupGrowth(t, "accept held") }

func testInterruptedGroupGrowth(t *testing.T, scenario string) {
	ctx := t.Context()
	f, err := fake.New(fake.Options{})
	if err != nil {
		t.Fatal(err)
	}
	wireState := &interruptedGrowthTransport{fake: f}
	wire := retryTransportFunc(func(req *http.Request) (*http.Response, error) {
		return wireState.roundTrip(t, req)
	})
	id, secret := f.ServiceAccount()
	client, err := k0rdent.New(f.Endpoint(), k0rdent.WithTransport(wire), k0rdent.WithCredential(k0rdent.NewServiceAccountCredential(id, secret, nil)))
	if err != nil {
		t.Fatal(err)
	}
	meta := &Meta{Client: client, Endpoint: f.Endpoint(), Region: "us-texas-1", Project: "demo", Wait: waitConfig{Interval: time.Millisecond, Timeout: time.Second}}
	p := inProcessGroupProvider{aiProvider: &aiProvider{}, meta: meta}
	pool := tftypes.Object{AttributeTypes: map[string]tftypes.Type{"size": tftypes.Number}}
	group := func(size int, description string) *protocolRun {
		counts := map[string]tftypes.Value{"gpu-workers": tftypes.NewValue(pool, map[string]tftypes.Value{"size": tftypes.NewValue(tftypes.Number, size)})}
		display := "fake-scale-partial-timeout"
		if description == "accept two hosts" {
			display = "capacity restored"
		}
		return newProtocolRunWithProvider(t, f.Endpoint(), instanceGroupResourceSuffix, map[string]tftypes.Value{
			"id": str("review-growth"), "cluster_type": str(testHeadRef),
			"display_name": str(display), "description": str(description),
			"node_pool": tftypes.NewValue(tftypes.Map{ElementType: pool}, counts),
		}, nil, p)
	}
	setup := group(1, "initial")
	empty := tftypes.NewValue(setup.obj, nil)
	initial := setup.apply(ctx, empty, setup.plan(empty, nil))
	if errs := diagnosticErrors(initial.diags); len(errs) != 0 {
		t.Fatalf("create: %v", errs)
	}
	grow := group(3, "initial")
	plan := grow.plan(initial.state, initial.private)
	wireState.hideSettled = scenario == "settled"
	first := grow.apply(ctx, initial.state, plan)
	wireState.hideSettled = false
	if errs := diagnosticErrors(first.diags); len(errs) == 0 || !slices.Equal(wireState.sizes, []int{3}) {
		t.Fatalf("first grow: writes %v, diagnostics %v", wireState.sizes, errs)
	}
	if scenario == "settled" {
		assertGroupSettledBeforeRetry(t, client)
	}
	if scenario == "correction" {
		first = wireState.interruptGrowthCorrection(t, client, grow, first)
	}
	if scenario == "accept held" {
		accept := group(2, "accept two hosts")
		first = accept.apply(ctx, first.state, accept.plan(first.state, first.private))
		if errs := diagnosticErrors(first.diags); len(errs) != 0 {
			t.Fatalf("accept held count: %v", errs)
		}
		grow = group(4, "accept two hosts")
	}
	recovered := grow.apply(ctx, first.state, grow.plan(first.state, first.private))
	want := []int{3, 2, 3}
	if scenario == "accept held" {
		want = []int{3, 2, 4}
	}
	if errs := diagnosticErrors(recovered.diags); len(errs) != 0 || !slices.Equal(wireState.sizes, want) {
		t.Fatalf("recovery: writes %v, want %v, diagnostics %v", wireState.sizes, want, errs)
	}
}

type interruptedGrowthTransport struct {
	fake                                                    *fake.Transport
	sizes                                                   []int
	hideSettled, loseCorrection, corrected, unrelatedChange bool
}

func (f *interruptedGrowthTransport) roundTrip(t *testing.T, req *http.Request) (*http.Response, error) {
	const path = "/compute/instance-groups/review-growth"
	groupRead := req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, path)
	if groupRead && f.hideSettled && len(f.sizes) != 0 {
		w := httptest.NewRecorder()
		writeTestError(t, w, http.StatusForbidden, "interrupted while waiting for growth")
		return w.Result(), nil
	}
	var size int
	if req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, path+"/scale") {
		var err error
		size, err = readProtocolScaleSize(t, req)
		if err != nil {
			return nil, err
		}
		f.sizes = append(f.sizes, size)
	}
	answer, err := f.fake.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if size == 2 && answer.StatusCode == http.StatusOK {
		f.corrected = true
		if f.loseCorrection {
			answer.Body.Close()
			w := httptest.NewRecorder()
			writeTestError(t, w, http.StatusForbidden, "lost correction response")
			return w.Result(), nil
		}
	}
	if groupRead && f.corrected && f.unrelatedChange && answer.StatusCode == http.StatusOK {
		return answerWithConcurrentGrowthMetadata(t, answer)
	}
	return answer, nil
}

func answerWithConcurrentGrowthMetadata(t *testing.T, answer *http.Response) (*http.Response, error) {
	defer answer.Body.Close()
	var group map[string]any
	if err := json.NewDecoder(answer.Body).Decode(&group); err != nil {
		return nil, err
	}
	group["displayName"] = "concurrent metadata change"
	group["updatedAt"] = "2026-12-01T00:00:01Z"
	w := httptest.NewRecorder()
	writeTestJSON(t, w, answer.StatusCode, group)
	return w.Result(), nil

}

func assertGroupSettledBeforeRetry(t *testing.T, client *k0rdent.ClientWithResponses) {
	t.Helper()
	ctx := t.Context()
	// Let the operation settle independently of the provider's apply.
	for range 2 {
		if _, err := client.GetInstanceGroupWithResponse(ctx, "us-texas-1", "demo", "review-growth", nil); err != nil {
			t.Fatal(err)
		}
	}
	answer, err := client.GetInstanceGroupWithResponse(ctx, "us-texas-1", "demo", "review-growth", nil)
	if err != nil {
		t.Fatal(err)
	}
	live := answer.JSON200
	if live == nil || stateString(live.State) != "active" || live.ExecutionId != nil || reasonString(live.StateReason) != "TIMEOUT" {
		t.Fatalf("growth must have settled before retry: %+v", live)
	}
}

func (f *interruptedGrowthTransport) interruptGrowthCorrection(t *testing.T, client *k0rdent.ClientWithResponses, grow *protocolRun, first applied) applied {
	t.Helper()
	ctx := t.Context()
	before, err := client.GetInstanceGroupWithResponse(ctx, "us-texas-1", "demo", "review-growth", nil)
	if err != nil || before.JSON200 == nil {
		t.Fatalf("read before correction: %v", err)
	}
	f.loseCorrection = true
	first = grow.apply(ctx, first.state, grow.plan(first.state, first.private))
	f.loseCorrection = false
	if errs := diagnosticErrors(first.diags); len(errs) == 0 || !slices.Equal(f.sizes, []int{3, 2}) {
		t.Fatalf("lost correction: writes %v, diagnostics %v", f.sizes, errs)
	}
	after, err := client.GetInstanceGroupWithResponse(ctx, "us-texas-1", "demo", "review-growth", nil)
	if err != nil || after.JSON200 == nil || !after.JSON200.UpdatedAt.After(*before.JSON200.UpdatedAt) {
		t.Fatalf("correction must advance updatedAt: %+v, %v", after, err)
	}
	f.unrelatedChange = true
	refused := grow.apply(ctx, first.state, grow.plan(first.state, first.private))
	f.unrelatedChange = false
	if errs := diagnosticErrors(refused.diags); len(errs) == 0 || !slices.Equal(f.sizes, []int{3, 2}) {
		t.Fatalf("concurrent change was not refused: writes %v, diagnostics %v", f.sizes, errs)
	}
	return first
}

// A plan without a refresh can name a release for a group that's gone. It has
// nothing to release and can't become a create, so it stops and says what does.
func TestInstanceGroupNamedReleaseOfAGoneGroupIsRefused(t *testing.T) {
	f := newNamedShrinkPlatform("")
	gone := false
	run := groupRecoveryProtocol(t, retryTransportFunc(func(req *http.Request) (*http.Response, error) {
		if gone {
			w := httptest.NewRecorder()
			writeTestError(t, w, http.StatusNotFound, "not found")
			return w.Result(), nil
		}
		return f.roundTrip(t, req)
	}), time.Second)
	initial := run(3)
	prior, private := initial.read(initial.config, nil)
	gone = true
	_, errs := run(2, namedShrinkNamed).tryPlan(prior, private)
	if len(errs) != 1 {
		t.Fatalf("errors %v, want one", errs)
	}
	containsAll(t, "the refusal", errs[0], `The instance group "pig" is gone`, "without `-refresh=false`", "plans a new instance group")
	if f.calls != 0 {
		t.Errorf("the plan sent %d writes", f.calls)
	}
}
