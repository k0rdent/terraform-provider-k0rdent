package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/instancegroup"
)

func (r *instanceGroupResource) scaleUp(ctx context.Context, target clusterTarget, held deleteIdentity, plan, state instanceGroupModel, previousReason *string) (groupScaleAttempt, diag.Diagnostics) {
	var diags diag.Diagnostics
	g := r.group(target, held)
	scale := g.groupGrowthTargets(ctx, plan, state, previousReason, &diags)
	if !diags.HasError() && scale.targets.Len() != 0 {
		diags.Append(g.scaleOnce(ctx, scale.targets.ScaleUpRequest(), &scale)...)
	}
	return scale, diags
}

// groupServer answers the first `refusals` scales with status and body, every
// later one with 200. Conflict reads show state. The next attempt sees recovery.
func groupServer(t *testing.T, state string, refusals int32, status int, body string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var posts, reads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost && posts.Add(1) <= refusals {
			w.WriteHeader(status)
			if _, err := w.Write([]byte(body)); err != nil {
				t.Errorf("write: %v", err)
			}
			return
		}
		live := state
		if r.Method == http.MethodGet && (reads.Add(1) == 1 || state == "updating" && reads.Load()%2 == 1) {
			live = "active"
		}
		group := map[string]any{"uid": heldUpdateUID,
			"id": "g1", "clusterType": "/v1/regions/test/compute/cluster-types/t", "state": live,
			"nodePools": []any{map[string]any{"nodePool": "workers", "desiredCount": 2}},
		}
		if err := json.NewEncoder(w).Encode(group); err != nil {
			t.Errorf("write: %v", err)
		}
	}))
	t.Cleanup(server.Close)
	return server, &posts
}

func scaleGroup(t *testing.T, server *httptest.Server, timeout time.Duration) diag.Diagnostics {
	t.Helper()
	return scaleGroupWithin(t, server, timeout, time.Minute)
}

// scaleGroupWithin is scaleGroup with the window a 503 is tolerated for.
func scaleGroupWithin(t *testing.T, server *httptest.Server, timeout, window time.Duration) diag.Diagnostics {
	t.Helper()
	meta := testClusterMeta(t, server.URL, timeout)
	meta.Wait.ProvisionalFailureWindow = window
	return scaleGroupWithMeta(meta)
}

func scaleContext(ctx context.Context, r *instanceGroupResource, id, uid string) context.Context {
	if uid == "" {
		uid = heldUpdateUID
	}
	p := &objectPin{target: clusterTarget{region: "test", project: "test"}, id: id, uid: uid}
	return withPermit(ctx, func(ctx context.Context) error {
		return verifyLive(ctx, p, r.reader(p.target, p.id), func(group instancegroup.Group) error {
			if observedSettlement(instanceGroupStates, group).outcome != settled {
				return fmt.Errorf("group has not settled")
			}
			return nil
		})
	})
}

func scaleGroupWithMeta(meta *Meta) diag.Diagnostics {
	return scaleGroupWithMetaAndUID(meta, "")
}

func scaleGroupWithMetaAndUID(meta *Meta, uid string) diag.Diagnostics {
	r := withMeta(&instanceGroupResource{}, meta)
	var body k0rdent.InstanceGroupScaleRequest
	pools := derefOrNil(body.NodePools)
	entry := zeroElem(pools)
	entry.NodePool, entry.Size = "workers", 3
	pools = append(pools, entry)
	body.NodePools = &pools
	g := r.group(clusterTarget{region: "test", project: "test"}, deleteIdentity{id: "g1", uid: uid})
	return g.scaleOnce(scaleContext(context.Background(), r, "g1", uid), body, &groupScaleAttempt{})
}

func diagText(diags diag.Diagnostics) string {
	var b strings.Builder
	for _, d := range diags {
		b.WriteString(d.Summary() + "\n" + d.Detail() + "\n")
	}
	return b.String()
}

const (
	settlingBody  = `{"error":{"code":409,"message":"a previous size change on this resource is still settling; retry shortly","requestId":"req-1"}}`
	inUseBody     = `{"error":{"code":409,"message":"conflict","requestId":"req-1","details":[{"reason":"CONFLICT_IN_USE","message":"conflict"}]}}`
	unconfirmed   = `{"error":{"code":503,"message":"the infrastructure service did not answer","requestId":"req-1"}}`
	overQuotaBody = `{"error":{"code":409,"reason":"QUOTA_EXCEEDED","requestId":"req-1",
		"message":"conflict: instance group scale would exceed the quota",
		"details":[{"reason":"QUOTA_EXCEEDED","message":"node_count: requested 3, 1 admissible (project limit binding)",
		"metadata":{"dimension":"node_count","requested":3,"admissible":1,"bindingScope":"project",
		"scopes":[{"scope":"project","targetId":"demo","limit":4,"used":3,"headroom":1}]}}]}}`
)

// "Retry shortly and the same request is admitted." Without the retry an apply
// that grows a group straight after creating it fails.
func TestInstanceGroupScaleRetriesTheSettlingConflict(t *testing.T) {
	server, posts := groupServer(t, "active", 2, http.StatusConflict, settlingBody)
	if diags := scaleGroup(t, server, time.Minute); diags.HasError() || posts.Load() != 3 {
		t.Errorf("posts=%d diags=%s", posts.Load(), diagText(diags))
	}
}

// A busy answer is a boundary, not permission to write to whatever later
// takes the group's id. The resend first confirms the held uid again.
func TestInstanceGroupScaleRechecksTheUIDBeforeAResend(t *testing.T) {
	posts := 0
	server := scaleReplacementServer(t, &posts)
	defer server.Close()

	var body k0rdent.InstanceGroupScaleRequest
	if err := json.Unmarshal([]byte(`{"nodePools":[{"nodePool":"workers","size":3}]}`), &body); err != nil {
		t.Fatal(err)
	}
	r := withMeta(&instanceGroupResource{}, testClusterMeta(t, server.URL, time.Minute))
	g := r.group(clusterTarget{region: "test", project: "test"}, deleteIdentity{id: "g1", uid: heldUpdateUID})
	diags := g.scaleOnce(scaleContext(context.Background(), r, "g1", heldUpdateUID), body, &groupScaleAttempt{})
	if posts != 1 || !diags.HasError() {
		t.Fatalf("posts=%d, diagnostics=%s, want the resend refused", posts, diagText(diags))
	}
	containsAll(t, "the resend's identity error", diagText(diags), "changed identity", otherUpdateUID)
}

func refusedResendCheckHandler(t *testing.T, posts, reads *atomic.Int32) http.Handler {
	t.Helper()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			posts.Add(1)
			w.WriteHeader(http.StatusConflict)
			if _, err := io.WriteString(w, settlingBody); err != nil {
				t.Errorf("write: %v", err)
			}
			return
		}
		if reads.Add(1) > 2 {
			<-r.Context().Done()
			return
		}
		if _, err := io.WriteString(w, `{"id":"g1","clusterType":"/v1/regions/test/compute/cluster-types/t","uid":"`+
			heldUpdateUID+`","state":"active","nodePools":[{"nodePool":"workers","desiredCount":2}]}`); err != nil {
			t.Errorf("write: %v", err)
		}
	})
}

// An interrupted read refuses the resend, so no scale request is in flight.
func TestInstanceGroupScaleRefusedResendCheckIsNotInFlight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var posts, reads atomic.Int32
		meta := &Meta{
			Client: testHandlerClient(t, refusedResendCheckHandler(t, &posts, &reads)),
			Region: "test", Project: "test",
			Wait: waitConfig{
				Timeout: 100 * time.Millisecond, Interval: time.Microsecond,
				ProvisionalFailureWindow: time.Minute,
			},
		}
		diags := scaleGroupWithMetaAndUID(meta, heldUpdateUID)
		text := diagText(diags)
		if !diags.HasError() || posts.Load() != 1 {
			t.Fatalf("posts=%d diagnostics=%s, want only the refused scale", posts.Load(), text)
		}
		if strings.Contains(text, "scale request was on its way") || strings.Contains(text, "may have admitted") {
			t.Errorf("the refused resend check is reported as a scale in flight:\n%s", text)
		}
	})
}

type transientResendCheckCase struct {
	name      string
	code      int
	drop      bool
	wantPosts int32
	wantReads int32
	wantError string
}

// A missing group or a permanent read failure refuses the resend. A temporary
// read failure is retried, with a fresh read before the next scale request.
func TestInstanceGroupScaleRetriesATransientResendCheck(t *testing.T) {
	for _, tc := range []transientResendCheckCase{
		{name: "404", code: http.StatusNotFound, wantPosts: 1, wantReads: 3, wantError: "disappeared"},
		{name: "500", code: http.StatusInternalServerError, wantPosts: 1, wantReads: 3, wantError: "the infrastructure service did not answer"},
		{name: "502", code: http.StatusBadGateway, wantPosts: 2, wantReads: 5},
		{name: "504", code: http.StatusGatewayTimeout, wantPosts: 2, wantReads: 5},
		{name: "403", code: http.StatusForbidden, wantPosts: 1, wantReads: 3, wantError: "the infrastructure service did not answer"},
		{name: "429", code: http.StatusTooManyRequests, wantPosts: 1, wantReads: 3, wantError: "the infrastructure service did not answer"},
		{name: "503", code: http.StatusServiceUnavailable, wantPosts: 2, wantReads: 5},
		{name: "dropped connection", drop: true, wantPosts: 2, wantReads: 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkTransientResendCheck(t, tc)
		})
	}
}

func checkTransientResendCheck(t *testing.T, tc transientResendCheckCase) {
	t.Helper()
	meta, posts, reads := transientResendCheckMeta(t, tc)
	diags := scaleGroupWithMetaAndUID(meta, heldUpdateUID)
	checkTransientResendCheckResult(t, tc, diags, posts.Load(), reads.Load())
}

func transientResendCheckMeta(t *testing.T, tc transientResendCheckCase) (*Meta, *atomic.Int32, *atomic.Int32) {
	t.Helper()
	var posts, reads atomic.Int32
	server := httptest.NewServer(transientResendCheckHandler(t, tc, &posts, &reads))
	t.Cleanup(server.Close)
	client, err := k0rdent.NewClientWithResponses(server.URL, k0rdent.WithHTTPClient(doerFunc(func(req *http.Request) (*http.Response, error) {
		if tc.drop && req.Method == http.MethodGet && reads.Load() == 2 {
			reads.Add(1)
			return nil, io.ErrUnexpectedEOF
		}
		return server.Client().Do(req)
	})))
	if err != nil {
		t.Fatal(err)
	}
	return &Meta{
		Client: client, Region: "test", Project: "test",
		Wait: waitConfig{
			Timeout: time.Minute, Interval: time.Microsecond,
			ProvisionalFailureWindow: time.Minute,
		},
	}, &posts, &reads
}

func transientResendCheckHandler(t *testing.T, tc transientResendCheckCase, posts, reads *atomic.Int32) http.Handler {
	t.Helper()
	group := `{"id":"g1","clusterType":"/v1/regions/test/compute/cluster-types/t","uid":"` + heldUpdateUID +
		`","state":"active","nodePools":[{"nodePool":"workers","desiredCount":2}]}`
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		body := group
		if posts.Load() == 0 && r.Method == http.MethodGet {
			body = `{"id":"g1","uid":"` + heldUpdateUID + `","state":"active"}`
		}
		if r.Method == http.MethodPost && posts.Add(1) == 1 {
			w.WriteHeader(http.StatusConflict)
			body = settlingBody
		} else if r.Method == http.MethodGet && reads.Add(1) == 3 && !tc.drop {
			w.WriteHeader(tc.code)
			body = unconfirmed
		}
		if _, err := io.WriteString(w, body); err != nil {
			t.Errorf("write: %v", err)
		}
	})
}

func checkTransientResendCheckResult(t *testing.T, tc transientResendCheckCase, diags diag.Diagnostics, posts, reads int32) {
	t.Helper()
	text := diagText(diags)
	if posts != tc.wantPosts || reads != tc.wantReads {
		t.Errorf("posts=%d reads=%d, want posts=%d reads=%d", posts, reads, tc.wantPosts, tc.wantReads)
	}
	if tc.wantError == "" {
		if diags.HasError() {
			t.Errorf("diagnostics=%s, want the scale to land", text)
		}
		return
	}
	if !diags.HasError() || !strings.Contains(text, tc.wantError) {
		t.Errorf("diagnostics=%s, want an error containing %q", text, tc.wantError)
	}
	if tc.code != http.StatusNotFound && strings.Contains(text, "disappeared") {
		t.Errorf("the platform's error was reported as a missing group: %s", text)
	}
}

// A temporary read failure while checking a conflict doesn't end the wait.
func TestInstanceGroupScaleRetriesATransientConflictCheck(t *testing.T) {
	var posts, reads atomic.Int32
	group := `{"id":"g1","clusterType":"/v1/regions/test/compute/cluster-types/t","uid":"` + heldUpdateUID +
		`","state":"active","nodePools":[{"nodePool":"workers","desiredCount":2}]}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		body := group
		if posts.Load() == 0 && r.Method == http.MethodGet {
			body = `{"id":"g1","uid":"` + heldUpdateUID + `","state":"active"}`
		}
		if r.Method == http.MethodPost && posts.Add(1) == 1 {
			w.WriteHeader(http.StatusConflict)
			body = settlingBody
		} else if r.Method == http.MethodGet && reads.Add(1) == 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			body = unconfirmed
		}
		if _, err := io.WriteString(w, body); err != nil {
			t.Errorf("write: %v", err)
		}
	}))
	defer server.Close()
	meta := testClusterMeta(t, server.URL, time.Minute)
	meta.Wait.Interval = time.Microsecond
	meta.Wait.ProvisionalFailureWindow = time.Minute
	diags := scaleGroupWithMetaAndUID(meta, heldUpdateUID)
	if diags.HasError() || posts.Load() != 2 || reads.Load() != 4 {
		t.Fatalf("posts=%d reads=%d diagnostics=%s, want an active group read before the resend",
			posts.Load(), reads.Load(), diagText(diags))
	}
}

// The contract calls this conflict reason-less, and the service writes it with
// details[].reason CONFLICT_IN_USE. Both have to be waited out.
func TestInstanceGroupScaleRetriesTheConflictAsTheServiceWritesIt(t *testing.T) {
	server, posts := groupServer(t, "active", 2, http.StatusConflict, inUseBody)
	if diags := scaleGroup(t, server, time.Minute); diags.HasError() || posts.Load() != 3 {
		t.Errorf("posts=%d diags=%s", posts.Load(), diagText(diags))
	}
}

// A group re-rendering for a security-group binding in the same apply answers
// the same conflict, and it clears when that finishes.
func TestInstanceGroupScaleWaitsOutAnotherOperation(t *testing.T) {
	server, posts := groupServer(t, "updating", 2, http.StatusConflict, settlingBody)
	if diags := scaleGroup(t, server, time.Minute); diags.HasError() || posts.Load() != 3 {
		t.Errorf("posts=%d diags=%s", posts.Load(), diagText(diags))
	}
}

// "Retry: unlike the 409s above, this condition does clear on its own."
func TestInstanceGroupScaleRetriesAnUnconfirmedPoolSize(t *testing.T) {
	server, posts := groupServer(t, "active", 2, http.StatusServiceUnavailable, unconfirmed)
	if diags := scaleGroup(t, server, time.Minute); diags.HasError() || posts.Load() != 3 {
		t.Errorf("posts=%d diags=%s", posts.Load(), diagText(diags))
	}
}

func TestInstanceGroupUpdateReportsAFailedScaleThatSettlesActive(t *testing.T) {
	for _, tc := range []struct{ reason, message string }{
		{"INSUFFICIENT_CAPACITY", "no GPU servers are available"},
		{"TIMEOUT", "Host reservation timed out."},
		{"CANCELLED", "Host reservation cancelled."},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			checkFailedGroupScale(t, tc.reason, tc.message)
		})
	}
}

func failedGroupScaleMeta(t *testing.T, reason, message string) *Meta {
	t.Helper()
	var scaled bool
	meta := testClusterMeta(t, "http://localhost", time.Minute)
	meta.Client = testHandlerClient(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodPost {
			scaled = true
		}
		body := deletingGroupBody("active")
		pools, ok := body["nodePools"].([]any)
		if !ok || len(pools) == 0 {
			t.Errorf("group fixture pools = %v", body["nodePools"])
			return
		}
		pool, ok := pools[0].(map[string]any)
		if !ok {
			t.Errorf("group fixture pool = %T", pools[0])
			return
		}
		body["nodePools"] = append(pools, map[string]any{
			"nodePool": "services", "desiredCount": 4, "readyCount": 3, "notReadyCount": 1,
		})
		if scaled {
			pool["desiredCount"], pool["readyCount"] = 3, 2
			body["stateReason"], body["stateMessage"] = reason, message
		}
		if req.Method == http.MethodPost {
			body["state"] = "updating"
			delete(body, "stateReason")
			delete(body, "stateMessage")
		}
		writeTestJSON(t, w, http.StatusOK, body)
	}))
	return meta
}

func checkFailedGroupScale(t *testing.T, reason, message string) {
	t.Helper()
	r := withMeta(&instanceGroupResource{}, failedGroupScaleMeta(t, reason, message))
	stateValues := opsGroup("active")
	stateValues["uid"] = str(identityHeld)
	stateValues["node_pool"] = poolValue(t, r, map[string]int64{"hosts": 1, "services": 4})
	stateRaw, s := testValue(t, r, stateValues)
	planValues := opsGroup("")
	planValues["node_pool"] = poolValue(t, r, map[string]int64{"hosts": 3, "services": 4})
	planRaw, _ := testValue(t, r, planValues)
	resp := resource.UpdateResponse{State: tfsdk.State{Raw: stateRaw, Schema: s.Schema}}
	r.Update(t.Context(), resource.UpdateRequest{
		State: tfsdk.State{Raw: stateRaw, Schema: s.Schema},
		Plan:  tfsdk.Plan{Raw: planRaw, Schema: s.Schema},
	}, &resp)

	text := diagText(resp.Diagnostics)
	if !resp.Diagnostics.HasError() {
		t.Fatal("an active group with a failed scale and only two hosts produced no error")
	}
	for _, want := range []string{
		"The instance group scale failed", reason, message,
		"desired count", "outside Terraform", "refresh",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("scale diagnostic lacks %q:\n%s", want, text)
		}
	}
	var got instanceGroupModel
	if d := resp.State.Get(t.Context(), &got); d.HasError() {
		t.Fatal(d)
	}
	want := poolMap(t, map[string]attr.Value{
		"hosts": types.Int64Value(2), "services": types.Int64Value(4),
	})
	if !got.NodePool.Equal(want) {
		t.Errorf("node_pool = %v, want %v", got.NodePool, want)
	}
}

type refusedGroupScaleCase struct {
	name, state, pools, request, expectedUID string
	succeeded                                bool
}

const refusedScaleFixtureUID = "00000000-0000-4000-8000-0000000000a1"

func TestInstanceGroupScaleConfirmsARefusedSize(t *testing.T) {
	const workersAtTarget = `{"nodePool":"workers","desiredCount":3,"readyCount":2,"notReadyCount":1}`
	const twoPools = `{"nodePools":[{"nodePool":"workers","size":3},{"nodePool":"services","size":1}]}`
	for _, tc := range []refusedGroupScaleCase{
		{name: "settled size matches", state: "active", pools: workersAtTarget, succeeded: true},
		{name: "held size differs", state: "active", pools: `{"nodePool":"workers","desiredCount":3,"readyCount":2,"notReadyCount":0}`},
		{name: "desired size differs", state: "active", pools: `{"nodePool":"workers","desiredCount":2,"readyCount":3,"notReadyCount":0}`},
		{name: "held size omitted", state: "active", pools: `{"nodePool":"workers","desiredCount":3,"readyCount":3}`},
		{name: "requested pool absent", state: "active", pools: `{"nodePool":"other","desiredCount":3,"readyCount":3,"notReadyCount":0}`},
		{name: "scale still in progress", state: "updating", pools: `{"nodePool":"workers","desiredCount":3,"readyCount":2,"notReadyCount":0}`},
		{name: "requested pool size already confirmed while updating", state: "updating", pools: workersAtTarget, succeeded: true},
		{name: "group has failed", state: "failed", pools: workersAtTarget},
		{name: "UID differs", state: "active", pools: workersAtTarget, expectedUID: "00000000-0000-4000-8000-0000000000a2"},
		{name: "both pools match", state: "active", request: twoPools, expectedUID: refusedScaleFixtureUID, succeeded: true,
			pools: workersAtTarget + `,{"nodePool":"services","desiredCount":1,"readyCount":1,"notReadyCount":0}`},
		{name: "second pool differs", state: "active", request: twoPools, expectedUID: refusedScaleFixtureUID,
			pools: workersAtTarget + `,{"nodePool":"services","desiredCount":1,"readyCount":0,"notReadyCount":0}`},
	} {
		t.Run(tc.name, func(t *testing.T) { checkRefusedGroupScale(t, tc) })
	}
}

func checkRefusedGroupScale(t *testing.T, tc refusedGroupScaleCase) {
	t.Helper()
	if tc.expectedUID == "" {
		tc.expectedUID = refusedScaleFixtureUID
	}
	const refusal = `{"error":{"code":422,"message":"the requested scale is invalid","requestId":"req-scale"}}`
	var posts, reads int
	meta := testClusterMeta(t, "http://localhost", time.Minute)
	meta.Client = testHandlerClient(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		body := `{"id":"g1","clusterType":"/v1/regions/test/compute/cluster-types/t","uid":"` + refusedScaleFixtureUID + `","state":"` + tc.state + `","nodePools":[` + tc.pools + `]}`
		if req.Method == http.MethodPost {
			posts++
			w.WriteHeader(http.StatusUnprocessableEntity)
			body = refusal
		} else {
			reads++
			if posts == 0 {
				body = `{"id":"g1","uid":"` + tc.expectedUID + `","state":"active"}`
			}
		}
		if _, err := io.WriteString(w, body); err != nil {
			t.Errorf("write scale fixture: %v", err)
		}
	}))
	request := tc.request
	if request == "" {
		request = `{"nodePools":[{"nodePool":"workers","size":3}]}`
	}
	var body k0rdent.InstanceGroupScaleRequest
	if err := json.Unmarshal([]byte(request), &body); err != nil {
		t.Fatal(err)
	}
	r := withMeta(&instanceGroupResource{}, meta)
	g := r.group(clusterTarget{region: "test", project: "test"}, deleteIdentity{id: "g1", uid: tc.expectedUID})
	diags := g.scaleOnce(scaleContext(t.Context(), r, "g1", tc.expectedUID), body, &groupScaleAttempt{})
	if posts != 1 || reads != 2 || diags.HasError() == tc.succeeded {
		t.Fatalf("posts=%d reads=%d, want one send and two reads, success=%t: %s", posts, reads, tc.succeeded, diagText(diags))
	}
	if !tc.succeeded && !strings.Contains(diagText(diags), "Request id: req-scale") {
		t.Errorf("the refusal lost its request ID: %s", diagText(diags))
	}
}

func runRefusedScaleUpdate(t *testing.T) (resource.UpdateResponse, int, int) {
	const refusal = `{"error":{"code":422,"message":"the requested scale is invalid","requestId":"req-scale"}}`
	var posts, reads int
	meta := testClusterMeta(t, "http://localhost", time.Minute)
	meta.Client = testHandlerClient(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if req.Method == http.MethodPost {
			posts++
			w.WriteHeader(http.StatusUnprocessableEntity)
			if _, err := io.WriteString(w, refusal); err != nil {
				t.Errorf("write scale refusal: %v", err)
			}
			return
		}
		reads++
		uid, size, notReady := heldUpdateUID, 2, 0
		if posts > 0 {
			uid, size, notReady = otherUpdateUID, 3, 1
		}
		body := fmt.Sprintf(`{"id":"g1","clusterType":"/v1/regions/test/compute/cluster-types/t","uid":%q,"state":"active",`+
			`"nodePools":[{"nodePool":"workers","desiredCount":%d,"readyCount":%d,"notReadyCount":%d}]}`,
			uid, size, size-notReady, notReady)
		if _, err := io.WriteString(w, body); err != nil {
			t.Errorf("write group: %v", err)
		}
	}))

	r := withMeta(&instanceGroupResource{}, meta)
	common := map[string]tftypes.Value{
		"id": str("g1"), "region": str("test"), "project": str("test"),
		"cluster_type": str("/v1/regions/test/compute/cluster-types/t"),
		"uid":          str(heldUpdateUID), "state": str("active"),
	}
	withSize := func(size int64) map[string]tftypes.Value {
		out := map[string]tftypes.Value{"node_pool": poolValue(t, r, map[string]int64{"workers": size})}
		for k, v := range common {
			out[k] = v
		}
		return out
	}
	stateRaw, s := testValue(t, r, withSize(2))
	planRaw, _ := testValue(t, r, withSize(3))
	state := tfsdk.State{Raw: stateRaw, Schema: s.Schema}
	req := resource.UpdateRequest{State: state, Plan: tfsdk.Plan{Raw: planRaw, Schema: s.Schema}}
	freshPrivate(t, &req.Private, nil)
	if d := recordUID(t.Context(), req.Private, heldUpdateUID); d.HasError() {
		t.Fatal(d)
	}
	resp := resource.UpdateResponse{State: state}
	r.Update(t.Context(), req, &resp)
	return resp, posts, reads
}

func TestInstanceGroupUpdateRejectsAnotherUIDAfterRefusedScale(t *testing.T) {
	resp, posts, reads := runRefusedScaleUpdate(t)
	if !resp.Diagnostics.HasError() {
		t.Fatal("an update confirmed a refused scale on another UID")
	}
	if posts != 1 || reads != 4 {
		t.Errorf("posts=%d reads=%d, want the update identity reads, one scale and its confirmation read", posts, reads)
	}
	if text := diagText(resp.Diagnostics); !strings.Contains(text, "Request id: req-scale") {
		t.Errorf("the original scale refusal did not survive:\n%s", text)
	}
	var out instanceGroupModel
	if d := resp.State.Get(t.Context(), &out); d.HasError() {
		t.Fatal(d)
	}
	if out.UID.ValueString() != heldUpdateUID {
		t.Errorf("uid = %q, want the held UID %q", out.UID.ValueString(), heldUpdateUID)
	}
}

func TestInstanceGroupScaleDoesNotReportThePreviousFailure(t *testing.T) {
	t.Run("on the first request", func(t *testing.T) { checkPreviousGroupScaleFailure(t, false, str(heldUpdateUID)) })
	t.Run("after a busy refusal", func(t *testing.T) { checkPreviousGroupScaleFailure(t, true, str(heldUpdateUID)) })
}

func TestInstanceGroupScaleRetriesWithThePrivateUIDFromLegacyState(t *testing.T) {
	// v0.1.0 stored the UID in private state only. Applying without refresh
	// leaves the new uid attribute null during the scale.
	checkPreviousGroupScaleFailure(t, true, tftypes.NewValue(tftypes.String, nil))
}

func groupWithPreviousScaleFailure(t *testing.T, retry bool) (*Meta, *int) {
	t.Helper()
	meta := testClusterMeta(t, "http://localhost", time.Minute)
	size, posts := 2, 0
	reason := "INSUFFICIENT_CAPACITY"
	if retry {
		reason = ""
	}
	meta.Client = testHandlerClient(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodPost {
			posts++
			if retry && posts == 1 {
				// A previous operation fails before the provider can resend this scale.
				reason = "INSUFFICIENT_CAPACITY"
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusConflict)
				if _, err := io.WriteString(w, settlingBody); err != nil {
					t.Errorf("write scale refusal: %v", err)
				}
				return
			}
			size = 3
		}
		var pools []map[string]any
		if strings.Contains(req.URL.Path, "/instance-groups/") {
			pools = []map[string]any{{"nodePool": "workers", "desiredCount": size, "readyCount": size, "notReadyCount": 0}}
		}
		writeTestJSON(t, w, http.StatusOK, map[string]any{
			"id": "g1", "uid": heldUpdateUID, "clusterType": testPinnedRef,
			"state": "active", "stateReason": reason, "nodePools": pools,
		})
	}))
	return meta, &posts
}

func checkPreviousGroupScaleFailure(t *testing.T, retry bool, stateUID tftypes.Value) {
	t.Helper()
	meta, posts := groupWithPreviousScaleFailure(t, retry)
	r := withMeta(&instanceGroupResource{}, meta)
	values := func(n int64) map[string]tftypes.Value {
		return map[string]tftypes.Value{
			"id": str("g1"), "region": str("test"), "project": str("test"), "uid": stateUID,
			"state": str("active"), "cluster_type": str(testPinnedRef),
			"node_pool": poolValue(t, r, map[string]int64{"workers": n}),
		}
	}
	stateRaw, s := testValue(t, r, values(2))
	planRaw, _ := testValue(t, r, values(3))
	state := tfsdk.State{Raw: stateRaw, Schema: s.Schema}
	req := resource.UpdateRequest{State: state, Plan: tfsdk.Plan{Raw: planRaw, Schema: s.Schema}}
	freshPrivate(t, &req.Private, nil)
	if d := recordUID(t.Context(), req.Private, heldUpdateUID); d.HasError() {
		t.Fatal(d)
	}
	resp := resource.UpdateResponse{State: state}
	r.Update(t.Context(), req, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("the settled scale was reported as failed: %s", diagText(resp.Diagnostics))
	}
	wantPosts := 1
	if retry {
		wantPosts = 2
	}
	if *posts != wantPosts {
		t.Errorf("scale posts = %d, want %d", *posts, wantPosts)
	}
	var got instanceGroupModel
	if d := resp.State.Get(t.Context(), &got); d.HasError() {
		t.Fatal(d)
	}
	want := poolMap(t, map[string]attr.Value{"workers": types.Int64Value(3)})
	if !got.NodePool.Equal(want) {
		t.Errorf("node_pool = %v, want %v", got.NodePool, want)
	}
}

func TestInstanceGroupScaleOutcomeUsesTheSettledObservation(t *testing.T) {
	t.Parallel()
	var reads int
	meta := testClusterMeta(t, "http://localhost", time.Minute)
	meta.Client = testHandlerClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reads++
		if reads > 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if _, err := fmt.Fprintf(w, `{"id":"g1","uid":%q,"state":"active","stateReason":"INSUFFICIENT_CAPACITY",`+
			`"stateMessage":"no hosts are available","clusterType":"/v1/regions/test/compute/cluster-types/t","nodePools":[]}`, heldUpdateUID); err != nil {
			t.Errorf("write group: %v", err)
		}
	}))
	r := withMeta(&instanceGroupResource{}, meta)
	target := clusterTarget{region: "test", project: "test"}
	_, diags := r.group(target, deleteIdentity{id: "g1", uid: heldUpdateUID}).settleAfterChange(t.Context(), groupScaleForTest(t))
	if text := diagText(diags); !diags.HasError() || !strings.Contains(text, "INSUFFICIENT_CAPACITY") ||
		!strings.Contains(text, "no hosts are available") {
		t.Errorf("the settled group's scale failure was lost: %s", text)
	}
	if reads != 1 {
		t.Errorf("got %d reads, want one settled observation", reads)
	}
}

func groupScaleForTest(t *testing.T) groupScaleAttempt {
	t.Helper()
	targets, invalid := instancegroup.NewPoolTargets(map[string]int64{"workers": 3})
	if invalid != nil {
		t.Fatal(invalid)
	}
	return groupScaleAttempt{targets: targets, previousReason: new("")}
}

func TestInstanceGroupRepeatingAReasonReportsOnlyTheRequestedShortfall(t *testing.T) {
	for _, tc := range []struct {
		name       string
		held       int32
		wantFailed bool
	}{
		{name: "shortfall on a sibling only", held: 3},
		{name: "shortfall on the requested pool", held: 2, wantFailed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			active, reason := k0rdent.InstanceGroupStateActive, k0rdent.StateReasonINSUFFICIENTCAPACITY
			notReady, siblingHeld := int32(0), int32(1)
			group := instancegroup.FromWire(k0rdent.InstanceGroup{Id: "g1", State: &active, StateReason: &reason,
				NodePools: &[]k0rdent.NodePool{
					{NodePool: "workers", DesiredCount: 3, ReadyCount: &tc.held, NotReadyCount: &notReady},
					{NodePool: "sibling", DesiredCount: 2, ReadyCount: &siblingHeld, NotReadyCount: &notReady},
				}})
			scale := groupScaleForTest(t)
			scale.previousReason = new(string(reason))
			var diags diag.Diagnostics
			addGroupScaleOutcomeError(&group, deleteIdentity{id: "g1"}, scale, &diags)
			if diags.HasError() != tc.wantFailed {
				t.Errorf("scale failed = %t, want %t: %s", diags.HasError(), tc.wantFailed, diagText(diags))
			}
		})
	}
}

func TestInstanceGroupScaleOutcomeRequiresTheHeldUID(t *testing.T) {
	const refusal = "RESERVATION_FAILED"
	meta := testClusterMeta(t, "http://localhost", time.Minute)
	meta.Client = testHandlerClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if _, err := fmt.Fprintf(w, `{"id":"g1","uid":%q,"state":"active","stateReason":%q,`+
			`"clusterType":"/v1/regions/test/compute/cluster-types/t","nodePools":[]}`, otherUpdateUID, refusal); err != nil {
			t.Errorf("write group: %v", err)
		}
	}))
	r := withMeta(&instanceGroupResource{}, meta)
	target := clusterTarget{region: "test", project: "test"}
	scale := groupScaleForTest(t)
	_, same := r.group(target, deleteIdentity{id: "g1", uid: otherUpdateUID}).settleAfterChange(t.Context(), scale)
	failed, replaced := r.group(target, deleteIdentity{id: "g1", uid: heldUpdateUID}).settleAfterChange(t.Context(), scale)
	if text := diagText(same); !same.HasError() || !strings.Contains(text, refusal) {
		t.Errorf("the held group's scale outcome was lost: %s", text)
	}
	if text := diagText(replaced); failed != nil || !replaced.HasError() || !strings.Contains(text, "changed identity") || strings.Contains(text, refusal) {
		t.Errorf("the replacement group's scale outcome was attributed to the held group: %s", text)
	}
}

// A failed group never becomes scalable by waiting, so the conflict is the
// answer, and the diagnostic has to say why.
func TestInstanceGroupScaleReportsAFailedGroupAtOnce(t *testing.T) {
	server, posts := groupServer(t, "failed", 100, http.StatusConflict, settlingBody)
	diags := scaleGroup(t, server, time.Minute)
	text := diagText(diags)
	if !diags.HasError() || posts.Load() != 1 || !strings.Contains(text, "is failed") ||
		!strings.Contains(text, "Request id: req-1") {
		t.Errorf("posts=%d diags=%s", posts.Load(), text)
	}
}

func TestInstanceGroupScaleStopsOnAnUnknownState(t *testing.T) {
	server, posts := groupServer(t, "quiescing", 100, http.StatusConflict, settlingBody)
	diags := scaleGroup(t, server, time.Hour)
	if !diags.HasError() || posts.Load() != 1 || !strings.Contains(diagText(diags), "quiescing") {
		t.Errorf("posts=%d diags=%s", posts.Load(), diagText(diags))
	}
}

// A conflict can't be judged when the read reports no state, so the refusal
// is the answer and the scale isn't sent again.
func TestInstanceGroupScaleReportsTheConflictWhenTheReadHasNoState(t *testing.T) {
	var posts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		body := `{"id":"g1","clusterType":"/v1/regions/test/compute/cluster-types/t","nodePools":[]}`
		if posts.Load() == 0 && r.Method == http.MethodGet {
			body = `{"id":"g1","uid":"` + heldUpdateUID + `","state":"active"}`
		}
		if r.Method == http.MethodPost && posts.Add(1) == 1 {
			w.WriteHeader(http.StatusConflict)
			body = settlingBody
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Errorf("write: %v", err)
		}
	}))
	t.Cleanup(server.Close)
	diags := scaleGroup(t, server, time.Minute)
	if !diags.HasError() || posts.Load() != 1 || !strings.Contains(diagText(diags), "Request id: req-1") {
		t.Errorf("posts=%d diags=%s", posts.Load(), diagText(diags))
	}
}

// Waiting out the window has a limit, and when it is reached the diagnostic is
// the platform's refusal, not only a timeout.
func TestInstanceGroupScaleTimeoutReportsTheRefusal(t *testing.T) {
	server, _ := groupServer(t, "active", 1<<30, http.StatusConflict, settlingBody)
	// One request, then a wait far longer than the timeout, so the deadline
	// lands in the wait and never inside a request.
	meta := testClusterMeta(t, server.URL, 500*time.Millisecond)
	meta.Wait.Interval = time.Hour
	r := withMeta(&instanceGroupResource{}, meta)
	var body k0rdent.InstanceGroupScaleRequest
	g := r.group(clusterTarget{region: "test", project: "test"}, deleteIdentity{id: "g1"})
	text := diagText(g.scaleOnce(scaleContext(context.Background(), r, "g1", heldUpdateUID), body, &groupScaleAttempt{}))
	for _, want := range []string{"409", "still settling", "Request id: req-1", "update` timeout"} {
		if !strings.Contains(text, want) {
			t.Errorf("diagnostic lacks %q:\n%s", want, text)
		}
	}
}

// The service also answers 503 for causes that never clear, such as quota
// enforcement it was never configured for. Retrying those for the whole update
// timeout would hold the apply for an hour, so a 503 is retried only briefly,
// and the diagnostic quotes the platform rather than guessing at the cause.
func TestInstanceGroupScaleGivesUpOnAPersistent503(t *testing.T) {
	const body = `{"error":{"code":503,"requestId":"req-1",` +
		`"message":"instance group \"g1\" is quota-accounted but quota enforcement is not configured on this compute instance",` +
		`"details":[{"reason":"UNAVAILABLE","message":"not configured"}]}}`
	server, posts := groupServer(t, "active", 1<<30, http.StatusServiceUnavailable, body)
	done := make(chan diag.Diagnostics, 1)
	go func() { done <- scaleGroupWithin(t, server, time.Hour, 30*time.Millisecond) }()
	select {
	case diags := <-done:
		text := diagText(diags)
		if !diags.HasError() || !strings.Contains(text, "quota enforcement is not configured") ||
			strings.Contains(text, "infrastructure service answers") {
			t.Errorf("posts=%d diags=%s", posts.Load(), text)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("still retrying a persistent 503 after %d posts", posts.Load())
	}
}

// When the timeout runs out while a scale is on its way, the platform may have
// admitted it, so the diagnostic must not say nothing was scaled.
func TestInstanceGroupScaleCutOffMidRequestMayHaveLanded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var posts atomic.Int32
		meta := &Meta{
			Client: testHandlerClient(t, scaleRequestHeldAtDeadline(t, &posts)),
			Region: "test", Project: "test",
			Wait: waitConfig{
				Timeout: 100 * time.Millisecond, Interval: time.Microsecond,
				ProvisionalFailureWindow: time.Minute,
			},
		}
		text := diagText(scaleGroupWithMeta(meta))
		if got := posts.Load(); got != 2 {
			t.Fatalf("scale sent %d requests, want the refusal then a retry held in flight", got)
		}
		if strings.Contains(text, "Nothing was scaled") || !strings.Contains(text, "-refresh-only") ||
			!strings.Contains(text, "may have") {
			t.Errorf("diagnostic:\n%s", text)
		}
	})
}

func scaleRequestHeldAtDeadline(t *testing.T, posts *atomic.Int32) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost {
			if err := json.NewEncoder(w).Encode(map[string]any{
				"id": "g1", "uid": heldUpdateUID, "clusterType": "/v1/regions/test/compute/cluster-types/t", "state": "active",
			}); err != nil {
				t.Errorf("write: %v", err)
			}
			return
		}
		if posts.Add(1) > 1 {
			if _, err := io.Copy(io.Discard, r.Body); err != nil {
				t.Errorf("read scale request: %v", err)
				return
			}
			<-r.Context().Done()
			return
		}
		w.WriteHeader(http.StatusConflict)
		if _, err := w.Write([]byte(settlingBody)); err != nil {
			t.Errorf("write: %v", err)
		}
	})
}

// The service builds some quota refusals with no binding scope, and the advice
// must still read as a sentence.
func TestInstanceGroupQuotaRefusalWithoutAScope(t *testing.T) {
	const body = `{"error":{"code":409,"reason":"QUOTA_EXCEEDED","requestId":"req-1","message":"over quota",
		"details":[{"reason":"QUOTA_EXCEEDED","metadata":{"dimension":"node_count","requested":2,"admissible":0}}]}}`
	server, _ := groupServer(t, "active", 100, http.StatusConflict, body)
	text := diagText(scaleGroup(t, server, time.Minute))
	for _, unwanted := range []string{"binding scope .", "the  limit", "gets the same answer", "at most 0", "under the limit"} {
		if strings.Contains(text, unwanted) {
			t.Errorf("diagnostic has %q:\n%s", unwanted, text)
		}
	}
	for _, want := range []string{"requested 2, admissible 0", "No increase fits", "if something was just deleted or shrunk, apply again."} {
		if !strings.Contains(text, want) {
			t.Errorf("diagnostic lacks %q:\n%s", want, text)
		}
	}
}

// A quota refusal is reported at once, with the numbers needed to fit and what
// to do when a delete or a shrink has just freed quota.
func TestInstanceGroupQuotaRefusalNamesTheNumbers(t *testing.T) {
	server, posts := groupServer(t, "active", 100, http.StatusConflict, overQuotaBody)
	diags := scaleGroup(t, server, time.Minute)
	text := diagText(diags)
	if !diags.HasError() || posts.Load() != 1 {
		t.Fatalf("posts=%d diags=%s", posts.Load(), text)
	}
	for _, want := range []string{
		"node_count", "requested 3", "admissible 1", "binding scope project",
		"project demo: limit 4, used 3, headroom 1", "at most 1 host", "Request id: req-1",
		"if something was just deleted or shrunk, apply again.",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("diagnostic lacks %q:\n%s", want, text)
		}
	}
}

// Each pool refusal needs a different action, and none of them clears by
// retrying the same request.
func TestInstanceGroupPoolRefusalsSayWhatToDo(t *testing.T) {
	for reason, advice := range map[string]string{
		"POOL_COUNT_MISMATCH":        "-refresh-only",
		"POOL_EMPTY":                 "cannot grow an empty pool",
		"POOL_HOSTS_NOT_PROVISIONED": "has not finished provisioning",
		"RESERVATION_RELEASED": "This instance group counts against organization limits, so the released pool cannot grow. " +
			"Run `terraform apply -replace=<address>`",
		"RESERVATION_DRIFTED": "administrator",
	} {
		t.Run(reason, func(t *testing.T) {
			body := `{"error":{"code":409,"message":"refused","requestId":"req-1","details":[{"reason":"` +
				reason + `","message":"refused"}]}}`
			server, posts := groupServer(t, "active", 100, http.StatusConflict, body)
			diags := scaleGroup(t, server, time.Minute)
			text := diagText(diags)
			if !diags.HasError() || posts.Load() != 1 || !strings.Contains(text, reason) ||
				!strings.Contains(text, advice) {
				t.Errorf("posts=%d diags=%s", posts.Load(), text)
			}
		})
	}
}

func poolValue(t *testing.T, r resource.Resource, sizes map[string]int64) tftypes.Value {
	t.Helper()
	var s resource.SchemaResponse
	r.Schema(context.Background(), resource.SchemaRequest{}, &s)
	object, ok := s.Schema.Type().TerraformType(context.Background()).(tftypes.Object)
	if !ok {
		t.Fatal("schema is not an object")
	}
	m, ok := object.AttributeTypes["node_pool"].(tftypes.Map)
	if !ok {
		t.Fatal("node_pool is not a map")
	}
	pool, ok := m.ElementType.(tftypes.Object)
	if !ok {
		t.Fatal("node_pool element is not an object")
	}
	elems := map[string]tftypes.Value{}
	for id, size := range sizes {
		elems[id] = tftypes.NewValue(pool, map[string]tftypes.Value{"size": tftypes.NewValue(tftypes.Number, size)})
	}
	return tftypes.NewValue(m, elems)
}

// planGrowth runs ModifyPlan for a group that grows workers from 6 to 8, against
// a platform reporting the given counts for it.
func planGrowth(t *testing.T, ready, notReady any) diag.Diagnostics {
	t.Helper()
	return planGrowthOf(t, "active", ready, notReady, nil)
}

// planGrowthOf is planGrowth for a group in state, with planned values that
// differ from state other than the pool size.
func planGrowthOf(t *testing.T, state string, ready, notReady any, planned map[string]tftypes.Value) diag.Diagnostics {
	t.Helper()
	return planGrowthFrom(t, state, ready, notReady, planned, nil)
}

// planGrowthFrom is planGrowthOf with more pools in state than the plan names,
// as an import of a sparse configuration leaves.
func planGrowthFrom(t *testing.T, state string, ready, notReady any, planned map[string]tftypes.Value, unnamed map[string]int64) diag.Diagnostics {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		pool := map[string]any{"nodePool": "workers", "desiredCount": 6}
		if ready != nil {
			pool["readyCount"], pool["notReadyCount"] = ready, notReady
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]any{
			"id": "g1", "clusterType": "/v1/regions/test/compute/cluster-types/t", "state": state,
			"nodePools": []any{pool},
		}); err != nil {
			t.Errorf("write: %v", err)
		}
	}))
	defer server.Close()

	r := withMeta(&instanceGroupResource{}, testClusterMeta(t, server.URL, time.Minute))
	common := map[string]tftypes.Value{
		"id": str("g1"), "region": str("test"), "project": str("test"),
		"cluster_type": str("/v1/regions/test/compute/cluster-types/t"),
	}
	with := func(size int64) map[string]tftypes.Value {
		out := map[string]tftypes.Value{"node_pool": poolValue(t, r, map[string]int64{"workers": size})}
		for k, v := range common {
			out[k] = v
		}
		return out
	}
	prior := with(6)
	if len(unnamed) > 0 {
		pools := map[string]int64{"workers": 6}
		for id, size := range unnamed {
			pools[id] = size
		}
		prior["node_pool"] = poolValue(t, r, pools)
	}
	stateRaw, s := testValue(t, r, prior)
	plan := with(8)
	for k, v := range planned {
		plan[k] = v
	}
	planRaw, _ := testValue(t, r, plan)
	resp := resource.ModifyPlanResponse{Plan: tfsdk.Plan{Raw: planRaw, Schema: s.Schema}}
	r.ModifyPlan(context.Background(), resource.ModifyPlanRequest{
		Config: tfsdk.Config{Raw: planRaw, Schema: s.Schema},
		Plan:   tfsdk.Plan{Raw: planRaw, Schema: s.Schema},
		State:  tfsdk.State{Raw: stateRaw, Schema: s.Schema},
	}, &resp)
	return resp.Diagnostics
}

// A pool whose desired size and held hosts disagree is refused any scale, so a
// plan that grows it is told before the apply fails.
func TestInstanceGroupPlanWarnsWhenAGrownPoolHasDiverged(t *testing.T) {
	diags := planGrowth(t, 3, 1)
	text := diagText(diags)
	if diags.HasError() || diags.WarningsCount() != 1 ||
		!strings.Contains(text, "asks for 6") || !strings.Contains(text, "holds 4") {
		t.Errorf("diags=%s", text)
	}
}

// After an import, state holds every pool the platform created, and a
// configuration that names fewer still scales the ones it grows. So it still
// warns.
func TestInstanceGroupPlanWarnsWithAPoolLeftOut(t *testing.T) {
	diags := planGrowthFrom(t, "active", 3, 1, nil, map[string]int64{"control-plane": 1})
	if text := diagText(diags); diags.HasError() || diags.WarningsCount() != 1 || !strings.Contains(text, "asks for 6") {
		t.Errorf("diags=%s", text)
	}
}

// Agreeing counts, or counts the platform could not read, are not a warning.
func TestInstanceGroupPlanDoesNotWarnWithoutADivergence(t *testing.T) {
	for name, counts := range map[string][2]any{"agree": {5, 1}, "absent": {nil, nil}} {
		t.Run(name, func(t *testing.T) {
			if diags := planGrowth(t, counts[0], counts[1]); len(diags) != 0 {
				t.Errorf("diags=%s", diagText(diags))
			}
		})
	}
}

func TestInstanceGroupPlanDoesNotWarnWhenAnotherPoolShrinks(t *testing.T) {
	group := &instanceGroupResource{}
	plan := map[string]tftypes.Value{
		"node_pool":     poolValue(t, group, map[string]int64{"workers": 8, "control-plane": 1}),
		"allow_replace": tftypes.NewValue(tftypes.Bool, true),
	}
	diags := planGrowthFrom(t, "active", 3, 1, plan, map[string]int64{"control-plane": 2})
	if len(diags) != 0 {
		t.Errorf("a replacement plan reported a scale warning: %s", diagText(diags))
	}
}

// While a scale is in flight desiredCount is already the new target and the
// hosts are still arriving, which is not a divergence.
func TestInstanceGroupPlanDoesNotWarnWhileTheGroupIsBusy(t *testing.T) {
	for _, state := range []string{"updating", "creating"} {
		if diags := planGrowthOf(t, state, 3, 1, nil); len(diags) != 0 {
			t.Errorf("%s: diags=%s", state, diagText(diags))
		}
	}
}

// A plan that replaces the group never sends the scale the warning is about.
// Each one permits the replacement: refused, it is an error and not a warning.
func TestInstanceGroupPlanDoesNotWarnOnAReplacement(t *testing.T) {
	allow := tftypes.NewValue(tftypes.Bool, true)
	for name, planned := range map[string]map[string]tftypes.Value{
		"cluster_type": {"cluster_type": str("/v1/regions/test/compute/cluster-types/other"), "allow_replace": allow},
		"id":           {"id": str("g2"), "allow_replace": allow},
		"project":      {"project": str("elsewhere"), "allow_replace": allow},
	} {
		if diags := planGrowthOf(t, "active", 3, 1, planned); len(diags) != 0 {
			t.Errorf("%s: diags=%s", name, diagText(diags))
		}
	}
}

// deleteServer accepts a delete and then answers reads in the order given,
// where "" is a 404.
func deleteServer(t *testing.T, states ...string) *httptest.Server {
	t.Helper()
	var reads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		i := int(reads.Add(1)) - 1
		if i >= len(states) {
			i = len(states) - 1
		}
		if states[i] == "" {
			w.WriteHeader(http.StatusNotFound)
			if _, err := w.Write([]byte(`{"error":{"code":404,"message":"not found"}}`)); err != nil {
				t.Errorf("write: %v", err)
			}
			return
		}
		if err := json.NewEncoder(w).Encode(map[string]any{
			"id": "g1", "clusterType": "/v1/regions/test/compute/cluster-types/t", "state": states[i],
		}); err != nil {
			t.Errorf("write: %v", err)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func waitDeleted(t *testing.T, server *httptest.Server, window time.Duration) error {
	t.Helper()
	meta := testClusterMeta(t, server.URL, time.Minute)
	meta.Wait.ProvisionalFailureWindow = window
	r := withMeta(&instanceGroupResource{}, meta)
	return instanceGroupStates.awaitDeleted(context.Background(), meta.Wait, "the instance group to finish deleting",
		r.reader(clusterTarget{region: "test", project: "test"}, "g1"))
}

// "From creating, the group stays in creating while its create is cancelled;
// a follow-up GET shows creating, then briefly failed, then 404." Destroying a
// group whose create timed out goes exactly this way.
func TestInstanceGroupDeleteWaitsThroughACancelledCreate(t *testing.T) {
	server := deleteServer(t, "creating", "creating", "failed", "failed", "")
	if err := waitDeleted(t, server, time.Minute); err != nil {
		t.Errorf("wait: %v", err)
	}
}

// "If the workflow fails, the group settles to failed and delete may be
// retried." A failure that stays is reported once the window passes.
func TestInstanceGroupDeleteReportsATeardownThatStaysFailed(t *testing.T) {
	server := deleteServer(t, "deleting", "failed")
	err := waitDeleted(t, server, 20*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "as failed") || !strings.Contains(err.Error(), "stayed that way") {
		t.Errorf("wait: %v", err)
	}
}

func TestInstanceGroupDeleteStopsOnAnUnknownState(t *testing.T) {
	server := deleteServer(t, "quiescing")
	err := waitDeleted(t, server, time.Hour)
	if err == nil || !strings.Contains(err.Error(), "quiescing") {
		t.Errorf("wait: %v", err)
	}
}

func TestInstanceGroupScaleEscapesPlatformPoolErrors(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		if err := json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{
			"code": 400, "message": "pool read failed \x1b[31mred", "requestId": "req-escape",
		}}); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	r := withMeta(&instanceGroupResource{}, testClusterMeta(t, server.URL, time.Minute))
	pools := func(sizes map[string]int64) types.Map {
		m := map[string]instanceGroupPoolModel{}
		for id, size := range sizes {
			m[id] = instanceGroupPoolModel{Size: types.Int64Value(size)}
		}
		v, diags := types.MapValueFrom(t.Context(), instanceGroupPoolObjectType(), m)
		if diags.HasError() {
			t.Fatalf("pools: %s", diagText(diags))
		}
		return v
	}
	plan := instanceGroupModel{NodePool: pools(map[string]int64{"workers": 2, "cpu-workers": 1})}
	state := instanceGroupModel{NodePool: pools(map[string]int64{"workers": 2})}
	scale, diags := r.scaleUp(t.Context(), clusterTarget{region: "test", project: "test"}, deleteIdentity{id: "g1"}, plan, state, nil)
	scaled := scale.targets.Len() != 0
	if scaled || !diags.HasError() {
		t.Fatalf("scaled = %v, diagnostics = %v", scaled, diags)
	}
	assertNoControlRunes(t, diags)
	if text := diagText(diags); !strings.Contains(text, `\x1b[31mred`) {
		t.Fatalf("escaped platform message is missing: %q", text)
	}
}

// When the plan couldn't read the group, the apply sizes an added pool. An id
// the group doesn't have is refused there as the plan refuses it, not sent as
// a scale the platform answers with a 422.
func TestInstanceGroupScaleRefusesAPoolTheGroupLacks(t *testing.T) {
	server, posts := groupServer(t, "active", 0, http.StatusOK, "")
	r := withMeta(&instanceGroupResource{}, testClusterMeta(t, server.URL, time.Minute))
	pools := func(sizes map[string]int64) types.Map {
		m := map[string]instanceGroupPoolModel{}
		for id, size := range sizes {
			m[id] = instanceGroupPoolModel{Size: types.Int64Value(size)}
		}
		v, diags := types.MapValueFrom(context.Background(), instanceGroupPoolObjectType(), m)
		if diags.HasError() {
			t.Fatalf("pools: %s", diagText(diags))
		}
		return v
	}
	plan := instanceGroupModel{NodePool: pools(map[string]int64{"workers": 2, "cpu-workers": 1})}
	state := instanceGroupModel{NodePool: pools(map[string]int64{"workers": 2})}
	scale, diags := r.scaleUp(context.Background(), clusterTarget{region: "test", project: "test"}, deleteIdentity{id: "g1"}, plan, state, nil)
	scaled := scale.targets.Len() != 0
	text := diagText(diags)
	if scaled || posts.Load() != 0 || !diags.HasError() || !strings.Contains(text, `has no pool "cpu-workers"`) ||
		!strings.Contains(text, `"workers"`) {
		t.Errorf("scaled=%v posts=%d diags=%s", scaled, posts.Load(), text)
	}
}

func scaleReplacementServer(t *testing.T, posts *int) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			(*posts)++
			if *posts == 1 {
				w.WriteHeader(http.StatusConflict)
				if _, err := io.WriteString(w, settlingBody); err != nil {
					t.Errorf("write: %v", err)
				}
				return
			}
		}
		uid := otherUpdateUID
		if *posts == 0 {
			uid = heldUpdateUID
		}
		body := `{"id":"g1","clusterType":"/v1/regions/test/compute/cluster-types/t","uid":"` + uid +
			`","state":"active","nodePools":[{"nodePool":"workers","desiredCount":2}]}`
		if _, err := io.WriteString(w, body); err != nil {
			t.Errorf("write: %v", err)
		}
	}))
}

// Infer the generated element type so its JSON tags cannot drift.
func zeroElem[S ~[]E, E any](_ S) (zero E) { return }
