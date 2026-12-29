package provider

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/action"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

const testPowerInstance = "inst-fedcba0987654321fedcba0987654321"

// powerAPI is one instance and the power action on it. refuse, when set,
// answers the action instead of accepting it, and hang never answers it,
// holding the request open until the client gives up, or for 5 seconds.
type powerAPI struct {
	refuse        func(w http.ResponseWriter)
	hang          bool
	withRateLimit bool

	mu      sync.Mutex
	sent    []string // the action in each power request's path
	after   func(string, map[string]any)
	traffic []string
}

func (a *powerAPI) serve(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(a.handler(t))
	t.Cleanup(server.Close)
	return server
}

func (a *powerAPI) handler(t *testing.T) http.HandlerFunc {
	t.Helper()
	const path = "/v1/regions/test/projects/test/compute/instances/" + testPowerInstance
	instance := map[string]any{
		"id": testPowerInstance, "uid": "fedcba09-8765-4321-fedc-ba0987654321", "state": "running",
		"hostname": "srv-gpu-1", "serverSlug": "gpu-1", "selfLink": path,
	}
	return func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		defer a.mu.Unlock()
		a.traffic = append(a.traffic, r.Method)
		if a.after != nil {
			defer a.after(r.Method, instance)
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == path:
			writeTestJSON(t, w, http.StatusOK, instance)
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, path+"/"):
			a.sent = append(a.sent, strings.TrimPrefix(r.URL.Path, path+"/"))
			a.answerPower(t, w, r, instance)
		default:
			writeTestError(t, w, http.StatusNotFound, "not found: instance")
		}
	}
}

func (a *powerAPI) answerPower(t *testing.T, w http.ResponseWriter, r *http.Request, instance map[string]any) {
	if a.hang {
		// Let go after a while, so a client that never gives up
		// fails the test rather than hanging it.
		a.mu.Unlock()
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
		a.mu.Lock()
		return
	}
	if a.refuse != nil {
		a.refuse(w)
		return
	}
	writeTestJSON(t, w, http.StatusAccepted, instance)
}

// A dropped connection can leave the handler running after the client returns.
func (a *powerAPI) seen() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.sent...)
}

func (a *powerAPI) action(t *testing.T) *instancePowerAction {
	t.Helper()
	return a.actionWaiting(t, time.Minute)
}

// actionWaiting is action with the provider's operation_timeout set to wait.
func (a *powerAPI) actionWaiting(t *testing.T, wait time.Duration) *instancePowerAction {
	t.Helper()
	endpoint := a.serve(t).URL
	meta := testClusterMeta(t, endpoint, wait)
	if a.withRateLimit {
		client, err := k0rdent.New(endpoint, k0rdent.WithTransport(newRateLimitTransport(testTransport(t))))
		if err != nil {
			t.Fatal(err)
		}
		meta.Client = client
	}
	return &instancePowerAction{meta: meta}
}

func powerConfig(verb string) map[string]tftypes.Value {
	return map[string]tftypes.Value{"instance_id": str(testPowerInstance), "server_slug": str("gpu-1"), "action": str(verb)}
}

func (a *powerAPI) invoke(t *testing.T, verb string) invoked {
	t.Helper()
	return a.invokeWith(t, powerConfig(verb), time.Minute)
}

// invokeWith runs the action with set as its configuration and the
// provider's operation_timeout set to wait.
func (a *powerAPI) invokeWith(t *testing.T, set map[string]tftypes.Value, wait time.Duration) invoked {
	t.Helper()
	return invokePower(t, a.actionWaiting(t, wait), set)
}

func invokePower(t *testing.T, act *instancePowerAction, set map[string]tftypes.Value) invoked {
	t.Helper()
	var mu sync.Mutex
	var out invoked
	resp := action.InvokeResponse{SendProgress: func(e action.InvokeProgressEvent) {
		mu.Lock()
		defer mu.Unlock()
		out.progress = append(out.progress, e.Message)
	}}
	act.Invoke(context.Background(), action.InvokeRequest{Config: actionConfig(t, act, set)}, &resp)
	out.diags = resp.Diagnostics
	return out
}

// powerRefusal answers the action with the contract's envelope, a
// details[0].reason when reason is set, and headers.
func powerRefusal(t *testing.T, status int, reason string, headers map[string]string, metadata map[string]any) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		for k, v := range headers {
			w.Header().Set(k, v)
		}
		body := map[string]any{"code": status, "message": "refused", "requestId": "req-9"}
		if reason != "" {
			detail := map[string]any{"reason": reason}
			if metadata != nil {
				detail["metadata"] = metadata
			}
			body["details"] = []any{detail}
		}
		writeTestJSON(t, w, status, map[string]any{"error": body})
	}
}

// landedAdvice is what only mayHaveLanded says.
const landedAdvice = "may or may not have run"

// The original action example supplies just instance_id and action. Validate
// through the protocol because calling ModifyPlan alone skips required inputs.
func TestPowerActionUpgradeWithoutServerSlug(t *testing.T) {
	t.Parallel()
	api := &powerAPI{}
	// The plan sees the registered name, but the invocation need not receive it.
	api.after = func(_ string, row map[string]any) { delete(row, "serverSlug") }
	act := api.action(t)
	config := actionConfig(t, act, map[string]tftypes.Value{
		"instance_id": str(testPowerInstance), "action": str("powerCycle"),
	})
	raw, err := tfprotov6.NewDynamicValue(config.Raw.Type(), config.Raw)
	if err != nil {
		t.Fatal(err)
	}
	server, ok := protocolServer(t).(tfprotov6.ActionServer)
	if !ok {
		t.Fatal("provider does not support actions")
	}
	valid, err := server.ValidateActionConfig(t.Context(), &tfprotov6.ValidateActionConfigRequest{
		ActionType: ResourceName(instancePowerActionSuffix), Config: &raw,
	})
	if err != nil {
		t.Fatal(err)
	}
	if errs := diagnosticErrors(valid.Diagnostics); len(errs) != 0 {
		t.Fatalf("validate: %v", errs)
	}

	var plan action.ModifyPlanResponse
	act.ModifyPlan(t.Context(), action.ModifyPlanRequest{Config: config}, &plan)
	if plan.Diagnostics.HasError() || plan.Diagnostics.WarningsCount() != 1 {
		t.Fatalf("plan: %v", plan.Diagnostics)
	}
	api.checkTraffic(t, "GET")

	var resp action.InvokeResponse
	act.Invoke(t.Context(), action.InvokeRequest{Config: config}, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("invoke: %v", resp.Diagnostics)
	}
	api.checkTraffic(t, "GET", "GET", "GET", "POST")
	if sent := api.seen(); !slices.Equal(sent, []string{"powerCycle"}) {
		t.Errorf("sent %q, want one powerCycle", sent)
	}
}

// An accepted action is sent once, on the path the contract names, and the
// invoke ends at the 202 without reading the instance again: nothing the
// platform reports would say the machine got there.
func TestThePowerActionIsSentOnceAndNotWaitedOn(t *testing.T) {
	t.Parallel()
	api := &powerAPI{}
	got := api.invoke(t, "powerCycle")
	if got.diags.HasError() {
		t.Fatalf("invoke: %v", got.diags.Errors())
	}
	sent := api.seen()
	if len(sent) != 1 || sent[0] != "powerCycle" {
		t.Errorf("sent %q, want one powerCycle", sent)
	}
	api.checkTraffic(t, "GET", "GET", "POST")
	said := got.said()
	for _, want := range []string{"accepted powerCycle", "`running`", "doesn't report when the machine gets there"} {
		if !strings.Contains(said, want) {
			t.Errorf("the action never said %q:\n%s", want, said)
		}
	}
}

func TestPowerActionRetriesATransportDeferral(t *testing.T) {
	t.Parallel()
	api := deferredPowerAPI(t)
	got := api.invoke(t, "powerCycle")
	if got.diags.HasError() {
		t.Fatalf("invoke after a 429: %v", got.diags.Errors())
	}
	sent := api.seen()
	if len(sent) != 2 || sent[0] != "powerCycle" || sent[1] != "powerCycle" {
		t.Errorf("sent %q, want two requests for one invocation", sent)
	}
	api.checkTraffic(t, "GET", "GET", "POST", "GET", "POST")
}

func (a *powerAPI) checkTraffic(t *testing.T, want ...string) {
	t.Helper()
	a.mu.Lock()
	defer a.mu.Unlock()
	if !slices.Equal(a.traffic, want) {
		t.Errorf("traffic %v, want %v", a.traffic, want)
	}
}

func deferredPowerAPI(t *testing.T) *powerAPI {
	t.Helper()
	deferral := powerRefusal(t, http.StatusTooManyRequests, "", map[string]string{"Retry-After": "0"}, nil)
	api := &powerAPI{withRateLimit: true}
	api.refuse = func(w http.ResponseWriter) {
		if len(api.sent) == 1 {
			deferral(w)
			return
		}
		writeTestJSON(t, w, http.StatusAccepted, map[string]any{"id": testPowerInstance})
	}
	return api
}

func TestPowerActionApplicationRetry(t *testing.T) {
	t.Parallel()
	t.Run("withSlug", func(t *testing.T) { checkPowerApplicationRetry(t, ptr("gpu-1")) })
	t.Run("withoutSlug", func(t *testing.T) { checkPowerApplicationRetry(t, nil) })
}

func checkPowerApplicationRetry(t *testing.T, server *string) {
	t.Helper()
	api := deferredPowerAPI(t)
	api.withRateLimit = false
	api.after = func(method string, row map[string]any) {
		if method == http.MethodPost {
			row["reservationUuid"] = "01234567-89ab-cdef-0123-456789abcdef"
		}
	}
	run := powerRun{meta: api.action(t).meta, target: clusterTarget{region: "test", project: "test"},
		id: testPowerInstance, server: server, action: "powerOff"}
	if _, err := run.sendPower(t.Context()); !errors.Is(err, errMissingProof) {
		t.Fatalf("without a permit: %v", err)
	}
	first, err := run.readTarget(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ctx := withPermit(t.Context(), run.verifyTarget(first))
	_, err = run.sendPower(ctx)
	if refusal, ok := errors.AsType[*k0rdent.APIError](err); !ok || refusal.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("want a deferred first attempt, got %v", err)
	}
	_, err = run.sendPower(ctx)
	if refused, ok := errors.AsType[powerTargetError](err); !ok || refused.error == nil {
		t.Fatalf("want a refused retry, got %v", err)
	}
	api.checkTraffic(t, "GET", "GET", "POST", "GET")
}

func TestPowerActionOwnershipFlip(t *testing.T) {
	for field, replacement := range map[string]any{
		"uid":        "01234567-89ab-cdef-0123-456789abcdef",
		"serverSlug": "gpu-2",
		"id":         "inst-0123456789abcdef0123456789abcdef",
		"state":      "deleting",
		"project":    "other",
		"selfLink":   "/v1/regions/other/projects/test/compute/instances/" + testPowerInstance,
		"deletedAt":  "2026-08-01T00:00:00Z",
		"execution":  map[string]any{"type": "deprovision"},
	} {
		for _, when := range []string{"plan", "preflight", "429"} {
			t.Run(when+"/"+field, func(t *testing.T) {
				t.Parallel()
				checkPowerFlip(t, when, field, replacement)
			})
		}
	}
	for _, field := range []string{"uid", "serverSlug", "state", "id"} {
		t.Run("missing/"+field, func(t *testing.T) {
			checkPowerFlip(t, "plan", field, nil)
		})
	}
	for field, replacement := range map[string]string{"hostname": "srv-gpu-2", "state": "deprovisioning"} {
		t.Run("429/changed/"+field, func(t *testing.T) {
			t.Parallel()
			checkPowerFlip(t, "429", field, replacement)
		})
	}
	for _, field := range []string{"reservationUuid", "instanceGroupUuid", "clusterUuid"} {
		t.Run("429/"+field, func(t *testing.T) {
			t.Parallel()
			checkPowerFlip(t, "429", field, "01234567-89ab-cdef-0123-456789abcdef")
		})
	}
}

func checkPowerFlip(t *testing.T, when, field string, replacement any) {
	t.Helper()
	t.Run("withSlug", func(t *testing.T) {
		checkPowerTarget(t, when, field, replacement, powerConfig("powerOff"))
	})
	// Only the configured machine check can detect a change to the slug alone.
	if field != "serverSlug" {
		t.Run("withoutSlug", func(t *testing.T) {
			set := powerConfig("powerOff")
			delete(set, "server_slug")
			checkPowerTarget(t, when, field, replacement, set)
		})
	}
}

func checkPowerTarget(t *testing.T, when, field string, replacement any, set map[string]tftypes.Value) {
	t.Helper()
	api := &powerAPI{}
	want := []string{"GET", "GET"}
	changeAfter := "GET"
	if when == "429" {
		api = deferredPowerAPI(t)
		want = []string{"GET", "GET", "POST", "GET"}
		changeAfter = "POST"
	}
	api.after = func(method string, row map[string]any) {
		if method == changeAfter {
			row[field] = replacement
		}
	}
	act := api.action(t)
	config := actionConfig(t, act, set)
	if when == "plan" {
		var plan action.ModifyPlanResponse
		act.ModifyPlan(t.Context(), action.ModifyPlanRequest{Config: config}, &plan)
		if plan.Diagnostics.HasError() || plan.Diagnostics.WarningsCount() != 1 {
			t.Fatal(plan.Diagnostics)
		}
		// A saved plan can run in a new provider process.
		act = &instancePowerAction{meta: testClusterMeta(t, act.meta.Endpoint, time.Minute)}
	}
	var resp action.InvokeResponse
	act.Invoke(t.Context(), action.InvokeRequest{Config: config}, &resp)
	api.checkTraffic(t, want...)
	if !resp.Diagnostics.HasError() || !strings.Contains(resp.Diagnostics.Errors()[0].Detail(), "No power action was dispatched") {
		t.Errorf("expected refusal before dispatch, got %v", resp.Diagnostics)
	}
}

// Each refusal is reported with what it means, the action is never sent a
// second time, and an in-flight refusal says how long to wait, from the
// header first, which the details only repeat, and from the details without
// one.
func TestAPowerActionRefusalSaysWhatToDo(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		refuse func(http.ResponseWriter)
		says   string
	}{
		"in flight, Retry-After": {powerRefusal(t, http.StatusConflict, powerActionInFlight,
			map[string]string{"Retry-After": "42"}, map[string]any{"retryAfterSeconds": 40}), "about 42 seconds"},
		"in flight, metadata only": {powerRefusal(t, http.StatusConflict, powerActionInFlight,
			nil, map[string]any{"retryAfterSeconds": 17}), "about 17 seconds"},
		"in flight, no wait given": {powerRefusal(t, http.StatusConflict, powerActionInFlight, nil, nil),
			"the platform's guard interval"},
		"unsupported":  {powerRefusal(t, http.StatusConflict, powerActionUnsupported, nil, nil), "invoking again won't help"},
		"unidentified": {powerRefusal(t, http.StatusConflict, powerTargetUnidentified, nil, nil), "Invoke the action again later"},
		"drifted":      {powerRefusal(t, http.StatusConflict, reservationDrifted, nil, nil), "might not be"},
		"unreachable":  {powerRefusal(t, http.StatusNotFound, powerTargetUnreachable, nil, nil), "no longer knows the machine"},
		"no instance":  {powerRefusal(t, http.StatusNotFound, "", nil, nil), "There's no instance"},
		"forbidden":    {powerRefusal(t, http.StatusForbidden, "", nil, nil), "may change instances"},
		"deleted":      {powerRefusal(t, http.StatusGone, "", nil, nil), "was deleted"},
		// Every 5xx may have run, and none is said to be safe to repeat.
		"500": {powerRefusal(t, http.StatusInternalServerError, "", nil, nil), landedAdvice},
		"502": {powerRefusal(t, http.StatusBadGateway, "", nil, nil), landedAdvice},
		"503": {powerRefusal(t, http.StatusServiceUnavailable, "", nil, nil), landedAdvice},
		"504": {powerRefusal(t, http.StatusGatewayTimeout, "", nil, nil), landedAdvice},
		"dropped connection": {func(w http.ResponseWriter) {
			hijacker, ok := w.(http.Hijacker)
			if !ok {
				t.Error("the test server can't drop a connection")
				return
			}
			conn, _, err := hijacker.Hijack()
			if err != nil {
				t.Errorf("hijack: %v", err)
				return
			}
			_ = conn.Close()
		}, landedAdvice},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			checkPowerRefusal(t, c.refuse, c.says)
		})
	}
}

// A plan that invokes the action reads the instance and says what will be
// sent to it, and sends nothing.
func TestAPowerActionPlanWarnsAndSendsNothing(t *testing.T) {
	t.Parallel()
	api := &powerAPI{}
	act := api.action(t)
	resp := action.ModifyPlanResponse{}
	act.ModifyPlan(context.Background(), action.ModifyPlanRequest{Config: actionConfig(t, act, powerConfig("powerOff"))}, &resp)
	if resp.Diagnostics.HasError() || resp.Diagnostics.WarningsCount() != 1 {
		t.Fatalf("plan: %v", resp.Diagnostics)
	}
	w := resp.Diagnostics.Warnings()[0]
	for _, want := range []string{"powerOff", testPowerInstance, "srv-gpu-1", "`running`"} {
		if !strings.Contains(w.Summary()+w.Detail(), want) {
			t.Errorf("the warning doesn't say %q: %s: %s", want, w.Summary(), w.Detail())
		}
	}
	if sent := api.seen(); len(sent) != 0 {
		t.Errorf("the plan sent %q", sent)
	}
}

// A request the platform never answers is cut off by timeouts.invoke, or by
// the provider's operation_timeout without one, and the error says it may
// have run, since it may have reached the platform first. The limit covers the
// read before the request too, so this runs on a virtual clock, where a busy
// machine doesn't use the limit up.
func TestAPowerActionTheAPINeverAnswersTimesOut(t *testing.T) {
	t.Parallel()
	timeouts := tftypes.Object{AttributeTypes: map[string]tftypes.Type{"invoke": tftypes.String}}
	block := powerConfig("powerCycle")
	block["timeouts"] = tftypes.NewValue(timeouts, map[string]tftypes.Value{"invoke": str("100ms")})
	for name, c := range map[string]struct {
		set  map[string]tftypes.Value
		wait time.Duration
	}{
		"timeouts.invoke":   {block, time.Hour},
		"operation_timeout": {powerConfig("powerCycle"), 100 * time.Millisecond},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				api := &powerAPI{hang: true}
				act := &instancePowerAction{meta: &Meta{
					Client: testHandlerClient(t, api.handler(t)), Region: "test", Project: "test",
					Wait: waitConfig{Timeout: c.wait, Interval: time.Microsecond},
				}}
				started := time.Now()
				got := invokePower(t, act, c.set)
				if took := time.Since(started); took != 100*time.Millisecond {
					t.Errorf("took %s, want the 100ms limit", took)
				}
				if !got.diags.HasError() {
					t.Fatal("a request with no answer succeeded")
				}
				if said := got.said(); !strings.Contains(said, landedAdvice) {
					t.Errorf("want %q in:\n%s", landedAdvice, said)
				}
			})
		})
	}
}

func checkPowerRefusal(t *testing.T, refuse func(http.ResponseWriter), want string) {
	t.Helper()
	api := &powerAPI{refuse: refuse}
	got := api.invoke(t, "powerOff")
	if !got.diags.HasError() {
		t.Fatal("a refused action succeeded")
	}
	said := got.said()
	if !strings.Contains(said, want) {
		t.Errorf("want %q in:\n%s", want, said)
	}
	// The platform's guard can refuse a second invoke although
	// nothing ran, so repeating one that may have run isn't safe.
	if want == landedAdvice && strings.Contains(said, "safe") {
		t.Errorf("calls invoking again safe:\n%s", said)
	}
	if sent := api.seen(); len(sent) != 1 {
		t.Errorf("sent the action %d times, want once", len(sent))
	}
}
