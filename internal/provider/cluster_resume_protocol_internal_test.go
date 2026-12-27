package provider

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// keptPlatform is the platform for a protocol run of one cluster. Each read
// of the cluster takes the next answer in reads, which rewrites the cluster's
// body, and the last answer repeats once they run out. Every other read is an
// empty list, and writes are recorded and answered with the cluster as the
// latest read left it.
type keptPlatform struct {
	mu           sync.Mutex
	reads        []func(body map[string]any)
	readFailures map[int]int // HTTP status by one-based cluster GET number.
	gets         int
	writes       []string
}

func keptPlatformBody() map[string]any {
	return map[string]any{
		"id": "c1", "clusterType": "/v1/regions/test/compute/cluster-types/test",
		"nodePools": []any{map[string]any{"id": "workers", "nodeCount": 1}}, "nodeCount": 1,
		"securityGroups": []any{}, "displayName": "old", "selfLink": identityPath, "uid": identityHeld,
		"state": "active", "createdAt": "2026-09-22T00:00:00Z", "updatedAt": "2026-09-22T00:00:00Z",
		"health": map[string]string{"state": "unknown"},
	}
}

func (p *keptPlatform) body() map[string]any {
	body := keptPlatformBody()
	if n := min(p.gets, len(p.reads)); n > 0 {
		p.reads[n-1](body)
	}
	return body
}

func (p *keptPlatform) server(t *testing.T) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		defer p.mu.Unlock()
		switch {
		case strings.HasSuffix(r.URL.Path, "/auth/token"):
			writeTestJSON(t, w, http.StatusOK, map[string]any{"access_token": "t", "token_type": "Bearer", "expires_in": 900})
		case r.Method == http.MethodGet && r.URL.Path == identityPath:
			p.gets++
			if status, fails := p.readFailures[p.gets]; fails {
				writeTestError(t, w, status, "fixture: cluster read failed")
				return
			}
			writeTestJSON(t, w, http.StatusOK, p.body())
		case r.Method == http.MethodGet:
			writeTestJSON(t, w, http.StatusOK, map[string]any{"items": []any{}, "events": []any{}})
		default:
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
			}
			p.writes = append(p.writes, r.Method+" "+r.URL.Path+" "+string(raw))
			writeTestJSON(t, w, http.StatusOK, p.body())
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func (p *keptPlatform) sent() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.writes...)
}

// keptRun is one apply of a cluster made under `on_create_timeout = "keep"`,
// driven as Terraform drives it: a refresh of the recorded state, the plan
// ModifyPlan makes from it, and that plan's apply.
type keptRun struct {
	// state is the cluster's lifecycle state as last recorded, before the
	// refresh, and "" none.
	state string
	// record is the create record private state holds.
	record createRecord
	// base is set in the configuration the state was made under, and change
	// in the one planned now.
	base, change map[string]tftypes.Value
	// limits is the timeouts block, 5s each when nil.
	limits map[string]string
	// legacy is the pre-consolidation private state, or nil to store record under cluster_create.
	legacy map[string][]byte
	// planOnly stops after planning so a test can inspect a replacement.
	planOnly bool
}

type keptResult struct {
	plan             protoPlan
	applied          applied
	record           createRecord
	refreshedPrivate []byte
}

func (k keptRun) run(t *testing.T, p *keptPlatform) keptResult {
	t.Helper()
	url := p.server(t).URL
	base := map[string]tftypes.Value{"id": str("c1"), "cluster_type": str("/v1/regions/test/compute/cluster-types/test"),
		"display_name": str("old"), "node_pool": workersValue(1), onCreateTimeoutAttribute: str(createTimeoutKeeps)}
	limits := k.limits
	if limits == nil {
		limits = map[string]string{"create": "5s", "update": "5s", "delete": "5s"}
	}
	made := newProtocolRun(t, url, clusterResourceSuffix, with(base, k.base), limits)
	run := newProtocolRun(t, url, clusterResourceSuffix, with(with(base, k.base), k.change), limits)

	var prior map[string]tftypes.Value
	if err := made.config.As(&prior); err != nil {
		t.Fatal(err)
	}
	state := tftypes.NewValue(tftypes.String, nil)
	if k.state != "" {
		state = str(k.state)
	}
	prior = with(prior, map[string]tftypes.Value{"region": str("test"), "project": str("test"),
		"uid": str(identityHeld), "state": state})
	private := map[string][]byte{"uid": []byte(`"` + identityHeld + `"`)}
	if k.legacy == nil || k.record.UID != "" {
		saved, err := json.Marshal(k.record)
		if err != nil {
			t.Fatal(err)
		}
		private["cluster_create"] = saved
	}
	for key, value := range k.legacy {
		private[key] = value
	}
	raw, err := json.Marshal(private)
	if err != nil {
		t.Fatal(err)
	}

	refreshed, refreshedPrivate := run.read(tftypes.NewValue(run.obj, prior), raw)
	plan := run.plan(refreshed, refreshedPrivate)
	if k.planOnly {
		return keptResult{plan: plan, refreshedPrivate: refreshedPrivate}
	}
	if len(plan.replace) != 0 {
		t.Fatalf("the plan replaces the cluster: %v", plan.replace)
	}
	got := run.apply(context.Background(), refreshed, plan)
	var after map[string][]byte
	var record createRecord
	if err := json.Unmarshal(got.private, &after); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(after["cluster_create"], &record); err != nil {
		t.Fatal(err)
	}
	return keptResult{plan: plan, applied: got, record: record}
}

// protoDiagText is a protocol response's diagnostics, one per line.
func protoDiagText(diags []*tfprotov6.Diagnostic) string {
	var b strings.Builder
	for _, d := range diags {
		b.WriteString(d.Severity.String() + ": " + d.Summary + ": " + d.Detail + "\n")
	}
	return b.String()
}

// protoStateOf is a cluster value's lifecycle state, and "" none.
func protoStateOf(t *testing.T, v tftypes.Value) string {
	t.Helper()
	var attrs map[string]tftypes.Value
	var state *string
	if err := v.As(&attrs); err != nil {
		t.Fatal(err)
	}
	if err := attrs["state"].As(&state); err != nil {
		t.Fatal(err)
	}
	if state == nil {
		return ""
	}
	return *state
}

func TestClusterResumeRecordsMetadataForTheNewlyListedPool(t *testing.T) {
	ctx := t.Context()
	p := &keptPlatform{reads: []func(map[string]any){func(body map[string]any) {
		// The plan omits the name. Only the pool metadata changes during this wait.
		delete(body, "displayName")
		body["clusterType"] = testPinnedRef
		body["nodePools"] = []any{
			map[string]any{"id": "workers", "nodeCount": 1},
			map[string]any{
				"id": "accelerators", "nodeCount": 2, "labels": map[string]string{"workload": "training"},
				"taints": []map[string]string{{"key": "workload", "effect": "NoSchedule"}},
			},
		}
	}}}
	r := withMeta(&clusterResource{}, testClusterMeta(t, p.server(t).URL, time.Minute))
	priorRaw, schema := testValue(t, r, clusterValues(testHeadRef, testPinnedRef, 1, creatingState))
	poolType := clusterPoolTFType()
	poolMap := tftypes.NewValue(tftypes.Map{ElementType: poolType}, map[string]tftypes.Value{
		"workers": clusterPoolTFValue(1),
		"accelerators": tftypes.NewValue(poolType, map[string]tftypes.Value{
			nameNodeCount: tftypes.NewValue(tftypes.Number, 2),
			nameLabels:    tftypes.NewValue(poolType.AttributeTypes[nameLabels], tftypes.UnknownValue),
			nameTaints:    tftypes.NewValue(poolType.AttributeTypes[nameTaints], tftypes.UnknownValue),
		}),
	})
	attrs := clusterValues(testHeadRef, testPinnedRef, 1, "")
	attrs[nameState] = tftypes.NewValue(tftypes.String, tftypes.UnknownValue)
	attrs[nameNodePool] = poolMap
	attrs[nameSecurityGroups] = stringList()
	planRaw, _ := testValue(t, r, attrs)
	prior := tfsdk.State{Raw: priorRaw, Schema: schema.Schema}
	req := resource.UpdateRequest{State: prior, Plan: tfsdk.Plan{Raw: planRaw, Schema: schema.Schema}}
	resp := resource.UpdateResponse{State: prior}
	u := clusterUpdate{r: r, req: &req, resp: &resp, h: heldTestCluster(r, identityHeld)}
	if d := prior.Get(ctx, &u.state); d.HasError() {
		t.Fatal(d)
	}
	if d := req.Plan.Get(ctx, &u.plan); d.HasError() {
		t.Fatal(d)
	}
	u.observed = u.state
	u.sendNothing(ctx, ctx, resumable[clusterModel]{
		kind: nameCluster, fallback: time.Minute, wait: func(context.Context) error { return nil },
		timeout: func(_ context.Context, fallback time.Duration) (time.Duration, diag.Diagnostics) {
			return fallback, nil
		},
		read: u.resumeRead,
	})
	if resp.Diagnostics.HasError() || !resp.State.Raw.IsFullyKnown() {
		t.Fatalf("resume wrote unresolved state: %v, %v", resp.Diagnostics, resp.State.Raw)
	}
	pool := tftypes.NewAttributePath().WithAttributeName(nameNodePool).WithElementKeyString("accelerators")
	for _, name := range []string{nameLabels, nameTaints} {
		value, _, err := tftypes.WalkAttributePath(resp.State.Raw, pool.WithAttributeName(name))
		if got, ok := value.(tftypes.Value); err != nil || !ok || got.IsNull() {
			t.Errorf("resumed pool %s = %v, want metadata from the settled read: %v", name, value, err)
		}
	}
	checkResumedAccelerators(t, resp.State.Raw, pool)
}

func checkResumedAccelerators(t *testing.T, state tftypes.Value, pool *tftypes.AttributePath) {
	t.Helper()
	taint := pool.WithAttributeName(nameTaints).WithElementKeyInt(0)
	for at, want := range map[*tftypes.AttributePath]string{
		pool.WithAttributeName(nameLabels).WithElementKeyString("workload"): "training",
		taint.WithAttributeName("key"):                                      "workload",
		taint.WithAttributeName("effect"):                                   "NoSchedule",
	} {
		v, _, err := tftypes.WalkAttributePath(state, at)
		if got, ok := v.(tftypes.Value); err != nil || !ok || !got.Equal(str(want)) {
			t.Errorf("resumed pool %s = %v, want %q, error %v", at, v, want, err)
		}
	}
}

func TestLegacyCreateRecordRecovery(t *testing.T) {
	t.Parallel()
	encode := func(value any) []byte {
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	digest := tokenDigest("durable-token")
	legacyFailure := func() memPrivate {
		return memPrivate{
			"failed_create": encode(map[string]any{"uid": identityHeld, "execution": pendingExecution, "completedAt": pendingCompleted}),
			"token_create":  []byte("true"), "create_token_tag": encode(digest),
		}
	}
	for _, tc := range []struct {
		name    string
		private memPrivate
		want    createRecord
	}{
		{"failed create", legacyFailure(), createRecord{UID: identityHeld, Execution: pendingExecution,
			CompletedAt: pendingCompleted, TokenSent: true, TagDigest: digest}},
		{"pending create", memPrivate{
			"pending_create": encode(map[string]any{"uid": identityHeld, "execution": pendingExecution}),
			"token_create":   []byte("true"), "create_token_tag": encode(digest),
		}, createRecord{UID: identityHeld, Execution: pendingExecution, TokenSent: true, TagDigest: digest}},
		{"another UID", memPrivate{
			"failed_create": encode(map[string]any{"uid": "another", "execution": "other", "completedAt": pendingCompleted}),
			"token_create":  []byte("true"), "create_token_tag": encode(digest),
		}, createRecord{UID: identityHeld, TokenSent: true, TagDigest: digest}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := loadCreateRecord(context.Background(), tc.private, identityHeld); got != tc.want {
				t.Errorf("record = %+v, want %+v", got, tc.want)
			}
		})
	}

	t.Run("partial migration with only the tag digest", func(t *testing.T) {
		now := clusterNow{uid: identityHeld, state: failedState, execution: pendingExecution,
			completed: pendingCompleted, status: "failed"}
		record := createRecord{UID: identityHeld, TagDigest: digest}
		got := recoverLegacyCreateRecord(context.Background(), legacyFailure(), record, now)
		want := createRecord{UID: identityHeld, Execution: pendingExecution,
			CompletedAt: pendingCompleted, TokenSent: true, TagDigest: digest}
		if got != want {
			t.Errorf("recovered record = %+v, want %+v", got, want)
		}
	})

	for _, tc := range []struct {
		name   string
		record createRecord
		legacy map[string][]byte
	}{
		{"consolidated control", createRecord{UID: identityHeld, Execution: pendingExecution,
			CompletedAt: pendingCompleted, TokenSent: true, TagDigest: digest}, nil},
		{"legacy protocol", createRecord{}, legacyFailure()},
		{"earlier partial migration", createRecord{UID: identityHeld, TokenSent: true, TagDigest: digest}, legacyFailure()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &keptPlatform{reads: []func(map[string]any){failedWithLegacyToken}}
			got := keptRun{state: failedState, record: tc.record, legacy: tc.legacy, planOnly: true}.run(t, p)
			if len(got.plan.replace) != 1 || got.plan.replace[0].String() != `AttributeName("state")` {
				t.Errorf("replacement paths = %v, want only state", got.plan.replace)
			}
		})
	}
}

func failedWithLegacyToken(body map[string]any) {
	failedUnderItsCreate(body)
	body["tags"] = map[string]any{createTokenTag(): "durable-token"}
}

func TestLegacyPendingRecord(t *testing.T) {
	t.Parallel()
	raw, err := json.Marshal(map[string]any{"uid": identityHeld, "execution": pendingExecution})
	if err != nil {
		t.Fatal(err)
	}
	p := &keptPlatform{reads: []func(map[string]any){failedWithLegacyToken}}
	got := keptRun{
		state:    failedState,
		record:   createRecord{UID: identityHeld, TagDigest: tokenDigest("durable-token")},
		legacy:   memPrivate{"pending_create": raw, "token_create": []byte("true")},
		planOnly: true,
	}.run(t, p)
	if len(got.plan.replace) != 1 || got.plan.replace[0].String() != `AttributeName("state")` {
		t.Errorf("replacement paths = %v, want only state", got.plan.replace)
	}
	var private memPrivate
	if err := json.Unmarshal(got.refreshedPrivate, &private); err != nil {
		t.Fatal(err)
	}
	if len(private["pending_create"]) != 0 {
		t.Error("refresh retained the pending key after saving the confirmed failure")
	}
}

func TestCreateRecordMigrationDoesNotRestoreClearedLegacyEvidence(t *testing.T) {
	raw, err := json.Marshal(createRecord{UID: identityHeld, Execution: pendingExecution, CompletedAt: pendingCompleted})
	if err != nil {
		t.Fatal(err)
	}
	private := memPrivate{"failed_create": raw}
	ctx := context.Background()
	migrated := createRecord{UID: identityHeld, Execution: pendingExecution, CompletedAt: pendingCompleted}
	if diags := migrated.save(ctx, private); diags.HasError() {
		t.Fatal(diags)
	}
	cleared := createRecord{UID: identityHeld}
	if diags := cleared.save(ctx, private); diags.HasError() {
		t.Fatal(diags)
	}
	if got := loadCreateRecord(ctx, private, identityHeld); got != cleared {
		t.Errorf("record after an intentional clear = %+v, want %+v", got, cleared)
	}
}

func TestAUIDOnlyCreateRecordIsNotWrittenWithoutLegacyKeys(t *testing.T) {
	private := memPrivate{}
	ctx := context.Background()
	if diags := (createRecord{UID: identityHeld}).save(ctx, private); diags.HasError() {
		t.Fatal(diags)
	}
	if raw := private[createRecordKey.name]; len(raw) != 0 {
		t.Errorf("a record with only the UID was written with no legacy keys: %s", raw)
	}
}

// A kept cluster whose own create is pending, with a plan that resumes it and
// writes the configured create token tag. The update's first read finds it
// `active` under another name, so there's nothing to wait for yet, and the
// confirm read finds it `failed` under its own create with the planned name
// back. That failure is the create's: the apply records it in the create
// record, warns once, and writes nothing to a cluster whose create failed.
func TestAFailedCreateFoundAtTheConfirmIsRecordedAndNothingIsWritten(t *testing.T) {
	t.Parallel()
	p := &keptPlatform{reads: []func(map[string]any){
		// The refresh: still creating under its own create.
		func(body map[string]any) {
			body["state"] = creatingState
			body["operation"] = map[string]any{"executionId": pendingExecution, "status": "running"}
		},
		// The update's first read.
		func(body map[string]any) {
			body["state"], body["displayName"] = "active", "new"
		},
		failedUnderItsCreate,
	}}
	got := keptRun{
		state:  creatingState,
		record: createRecord{UID: identityHeld, Execution: pendingExecution, TokenSent: true},
		base:   map[string]tftypes.Value{createTokenAttribute: str("tok-a")},
	}.run(t, p)

	text := protoDiagText(got.applied.diags)
	if writes := p.sent(); len(writes) != 0 {
		t.Errorf("writes %v, want none to a cluster whose create failed", writes)
	}
	if len(diagnosticErrors(got.applied.diags)) != 0 || strings.Count(text, failedCreateSummary) != 1 {
		t.Errorf("want the one create-failure warning, diagnostics:\n%s", text)
	}
	if !got.record.failed() || !got.record.CompletedAt.Equal(pendingCompleted) {
		t.Errorf("create record %+v, want the failure recorded", got.record)
	}
	if s := protoStateOf(t, got.applied.state); s != failedState {
		t.Errorf("recorded state %q, want failed", s)
	}
}

// noLifecycleState answers a read of the cluster with no lifecycle state.
func noLifecycleState(body map[string]any) { delete(body, "state") }

func creatingUnderItsCreate(body map[string]any) {
	body["state"] = creatingState
	body["operation"] = map[string]any{"executionId": pendingExecution, "status": "running"}
}

// A kept cluster recorded with no lifecycle state, which reads with none
// until the update waits for it, is waited for under the create's timeout and
// recorded `active`. Nothing is written.
func TestAKeptClusterWithNoStateIsWaitedForUntilActive(t *testing.T) {
	t.Parallel()
	p := &keptPlatform{reads: []func(map[string]any){noLifecycleState, noLifecycleState, func(map[string]any) {}}}
	got := keptRun{record: createRecord{UID: identityHeld, Execution: pendingExecution}}.run(t, p)
	text := protoDiagText(got.applied.diags)
	if len(got.applied.diags) != 0 || len(p.sent()) != 0 {
		t.Fatalf("writes %v, diagnostics:\n%s", p.sent(), text)
	}
	if s := protoStateOf(t, got.applied.state); s != "active" {
		t.Errorf("recorded state %q, want active", s)
	}
}

// A resumed create whose wait ends but whose readback has no lifecycle state
// isn't recorded ready: the apply fails, nothing is written, and state keeps
// the cluster as the update's first read found it.
func TestAResumedReadbackWithNoStateIsNotReady(t *testing.T) {
	t.Parallel()
	p := &keptPlatform{reads: []func(map[string]any){
		creatingUnderItsCreate, creatingUnderItsCreate, func(map[string]any) {}, noLifecycleState,
	}}
	got := keptRun{state: creatingState, record: createRecord{UID: identityHeld, Execution: pendingExecution}}.run(t, p)
	text := protoDiagText(got.applied.diags)
	if errs := diagnosticErrors(got.applied.diags); len(errs) != 1 ||
		!strings.Contains(text, "Could not confirm the resumed cluster is ready: The cluster read returned no lifecycle state. Nothing was written. Plan again to retry readiness.") {
		t.Fatalf("want the one readiness error, diagnostics:\n%s", text)
	}
	if len(p.sent()) != 0 {
		t.Errorf("writes %v, want none", p.sent())
	}
	if s := protoStateOf(t, got.applied.state); s != creatingState {
		t.Errorf("recorded state %q, want creating", s)
	}
}

// A resumed create whose wait reads another cluster at the held address stops
// on the identity error, not as a create that couldn't be waited for, and
// writes nothing.
func TestAResumedWaitThatReadsAnotherClusterStopsOnItsIdentity(t *testing.T) {
	t.Parallel()
	p := &keptPlatform{reads: []func(map[string]any){
		creatingUnderItsCreate, creatingUnderItsCreate, func(body map[string]any) { body["uid"] = identityOther },
	}}
	got := keptRun{state: creatingState, record: createRecord{UID: identityHeld, Execution: pendingExecution}}.run(t, p)
	text := protoDiagText(got.applied.diags)
	if errs := diagnosticErrors(got.applied.diags); len(errs) != 1 ||
		!strings.Contains(text, "Could not confirm the cluster's identity: Nothing was written. Plan again.") ||
		strings.Contains(text, failedCreateSummary) {
		t.Fatalf("want the one identity error, diagnostics:\n%s", text)
	}
	if len(p.sent()) != 0 {
		t.Errorf("writes %v, want none", p.sent())
	}
}

// failedUnder answers a read of the cluster in state, under the pending
// create's own execution, failed and completed at completed.
func failedUnder(state, completed string) func(map[string]any) {
	return func(body map[string]any) {
		body["state"] = state
		body["operation"] = map[string]any{"executionId": pendingExecution, "status": "failed", "completedAt": completed}
	}
}

// A cluster whose own pending create was last read `failed` is waited on, and
// the wait reads it `active` before it reads `failed` again. That `failed`
// isn't the create's failure, since the create got the cluster to `active`:
// the apply fails with the cluster still failed, the create record stays
// pending, and nothing is written.
func TestAFailureAfterTheWaitSawActiveIsNotTheCreates(t *testing.T) {
	t.Parallel()
	const past, future = "2026-01-01T00:00:00Z", "2099-01-01T00:00:00Z"
	p := &keptPlatform{reads: []func(map[string]any){
		failedUnder(failedState, past),   // the refresh
		failedUnder(failedState, future), // the update's first read, inside the failure window
		failedUnder("active", past),
		failedUnder(failedState, past),
	}}
	got := keptRun{state: failedState, record: createRecord{UID: identityHeld, Execution: pendingExecution},
		change: map[string]tftypes.Value{"cluster_type": str("/v1/regions/test/compute/cluster-types/test/")}}.run(t, p)
	text := protoDiagText(got.applied.diags)
	if errs := diagnosticErrors(got.applied.diags); len(errs) != 1 || !strings.Contains(text, "The cluster is still failed: ") ||
		strings.Contains(text, failedCreateSummary) {
		t.Fatalf("want the one still-failed error and no create failure, diagnostics:\n%s", text)
	}
	if !got.record.pending() {
		t.Errorf("create record %+v, want it still pending", got.record)
	}
	if len(p.sent()) != 0 {
		t.Errorf("writes %v, want none", p.sent())
	}
}

// A kept cluster under `on_failed = "keep"`, whose create's failure is
// already recorded and which the update reads `failed`, isn't waited on: the
// configuration keeps a failed cluster as it is. The apply records it
// `failed`, says nothing and writes nothing.
func TestOnFailedKeepStopsAResumeWaitingOutAFailedCluster(t *testing.T) {
	t.Parallel()
	p := &keptPlatform{reads: []func(map[string]any){
		creatingUnderItsCreate, // the refresh
		func(body map[string]any) { body["state"] = failedState },
		func(body map[string]any) {
			body["state"] = failedState
			body["operation"] = map[string]any{"executionId": "other-9", "status": "failed", "completedAt": "2026-01-01T00:00:00Z"}
		},
	}}
	got := keptRun{state: creatingState,
		record: createRecord{UID: identityHeld, Execution: pendingExecution, CompletedAt: pendingCompleted},
		base:   map[string]tftypes.Value{onFailedAttribute: str(failedKept)},
		change: map[string]tftypes.Value{"cluster_type": str("/v1/regions/test/compute/cluster-types/test/")}}.run(t, p)
	if len(got.applied.diags) != 0 || p.gets != 3 || len(p.sent()) != 0 {
		t.Fatalf("%d reads, want 3, writes %v, diagnostics:\n%s", p.gets, p.sent(), protoDiagText(got.applied.diags))
	}
	if s := protoStateOf(t, got.applied.state); s != failedState {
		t.Errorf("recorded state %q, want failed", s)
	}
}

// A kept cluster the update first reads `active` under another name, and its
// confirm read then finds with no lifecycle state, isn't waited for: only a
// cluster with no state when the resume began waits for one to appear. The
// apply records no state and writes nothing.
func TestAConfirmReadWithNoStateDoesNotStartAWait(t *testing.T) {
	t.Parallel()
	p := &keptPlatform{reads: []func(map[string]any){
		creatingUnderItsCreate, // the refresh
		func(body map[string]any) { body["displayName"] = "new" },
		noLifecycleState,
		func(map[string]any) {},
	}}
	got := keptRun{state: creatingState, record: createRecord{UID: identityHeld, Execution: pendingExecution}}.run(t, p)
	if len(got.applied.diags) != 0 || p.gets != 3 || len(p.sent()) != 0 {
		t.Fatalf("%d reads, want 3, writes %v, diagnostics:\n%s", p.gets, p.sent(), protoDiagText(got.applied.diags))
	}
	if s := protoStateOf(t, got.applied.state); s != "" {
		t.Errorf("recorded state %q, want none", s)
	}
}

// failedUnderAnother answers a read of the cluster in state, under another
// execution than the pending create's, failed long ago.
func failedUnderAnother(state string) func(map[string]any) {
	return func(body map[string]any) {
		body["state"] = state
		body["operation"] = map[string]any{"executionId": "other-9", "status": "failed", "completedAt": "2026-01-01T00:00:00Z"}
	}
}

// A resume proves and records the cluster's own create failed, then the
// confirm read finds the cluster `creating` again and the resume waits once
// more. When that wait finds the same failure, it's no longer a pending
// create's: it isn't recorded a second time, and the apply fails on it.
func TestARecordedCreateFailureIsNotRecordedAgain(t *testing.T) {
	t.Parallel()
	p := &keptPlatform{reads: []func(map[string]any){
		failedUnderAnother(failedState), // the refresh
		failedUnderAnother(failedState), // the plan's read for the respelled cluster_type
		failedUnderItsCreate,
		failedUnderAnother(creatingState), // the confirm
		failedUnderItsCreate,
	}}
	got := keptRun{state: failedState, record: createRecord{UID: identityHeld, Execution: pendingExecution},
		change: map[string]tftypes.Value{"cluster_type": str("/v1/regions/test/compute/cluster-types/test/")}}.run(t, p)
	text := protoDiagText(got.applied.diags)
	if errs := diagnosticErrors(got.applied.diags); len(errs) != 1 || !strings.Contains(text, "The cluster's create failed: ") ||
		strings.Count(text, failedCreateSummary) != 1 {
		t.Fatalf("want the create failure recorded once, then the create-failed error, diagnostics:\n%s", text)
	}
	if !got.record.failed() || !got.record.CompletedAt.Equal(pendingCompleted) {
		t.Errorf("create record %+v, want the failure recorded", got.record)
	}
	if len(p.sent()) != 0 {
		t.Errorf("writes %v, want none", p.sent())
	}
}

// A resumed create waits under the create's timeout, not the update's: with
// `create` at 1s and `update` at 3s, a cluster that stays `creating` stops the
// wait after 1s, and the apply says the cluster is still being created.
func TestAResumeWaitsUnderTheCreateTimeoutNotTheUpdates(t *testing.T) {
	t.Parallel()
	p := &keptPlatform{reads: []func(map[string]any){creatingUnderItsCreate}}
	got := keptRun{state: creatingState, record: createRecord{UID: identityHeld, Execution: pendingExecution},
		limits: map[string]string{"create": "1s", "update": "3s", "delete": "5s"}}.run(t, p)
	text := protoDiagText(got.applied.diags)
	if errs := diagnosticErrors(got.applied.diags); len(errs) != 1 ||
		!strings.Contains(text, "The cluster is still being created: ") {
		t.Fatalf("want the one still-being-created error, diagnostics:\n%s", text)
	}
	if !strings.Contains(text, "waited 1s for the cluster to finish creating") {
		t.Errorf("the resume didn't stop at the create's 1s timeout (an update's 3s would say \"waited 3s\"), diagnostics:\n%s", text)
	}
	if len(p.sent()) != 0 {
		t.Errorf("writes %v, want none", p.sent())
	}
}

// A kept cluster with no confirmed state, whose plan only resumes it, ends the
// update once the resume records it `active`: the readback is the last read,
// so a later one that finds the cluster `updating` is never made or recorded.
func TestAResumeOfAPlanThatOnlyResumesEndsTheUpdate(t *testing.T) {
	t.Parallel()
	active := func(map[string]any) {}
	p := &keptPlatform{reads: []func(map[string]any){
		noLifecycleState, // the refresh
		noLifecycleState, // the update's first read
		active,           // the wait
		active,           // the readback
		func(body map[string]any) { body["state"] = "updating" },
	}}
	got := keptRun{record: createRecord{UID: identityHeld, Execution: pendingExecution}}.run(t, p)
	text := protoDiagText(got.applied.diags)
	if len(got.applied.diags) != 0 || len(p.sent()) != 0 {
		t.Fatalf("writes %v, diagnostics:\n%s", p.sent(), text)
	}
	if s := protoStateOf(t, got.applied.state); p.gets != 4 || s != "active" {
		t.Errorf("%d reads and recorded state %q, want 4 and active: the update went on past the resume's readback", p.gets, s)
	}
}

// Teardown at the update preflight ends the resume even if a later
// observation would have suggested a recoverable create failure.
func TestKeptClusterRefusesDeletingPreflight(t *testing.T) {
	t.Parallel()
	p := &keptPlatform{reads: []func(map[string]any){
		creatingUnderItsCreate,
		func(body map[string]any) { body["state"], body["displayName"] = "deleting", "new" },
		failedUnderItsCreate,
	}}
	got := keptRun{
		state:  creatingState,
		record: createRecord{UID: identityHeld, Execution: pendingExecution, TokenSent: true},
		base:   map[string]tftypes.Value{createTokenAttribute: str("tok-a")},
	}.run(t, p)
	checkTeardown(t, got.applied)
	if p.gets != 2 || len(p.sent()) != 0 {
		t.Errorf("read %d times and sent %v after teardown", p.gets, p.sent())
	}
}
