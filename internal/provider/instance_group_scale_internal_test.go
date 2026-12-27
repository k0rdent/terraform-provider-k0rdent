package provider

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// groupServer answers the first `refusals` scales with status and body, every
// later one with 200, and every read with a group in state.
func groupServer(t *testing.T, state string, refusals int32, status int, body string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var posts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost && posts.Add(1) <= refusals {
			w.WriteHeader(status)
			if _, err := w.Write([]byte(body)); err != nil {
				t.Errorf("write: %v", err)
			}
			return
		}
		group := map[string]any{
			"id": "g1", "clusterType": "/v1/regions/test/compute/cluster-types/t", "state": state,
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

func scaleGroupWithMeta(meta *Meta) diag.Diagnostics {
	return scaleGroupWithMetaAndUID(meta, "")
}

func scaleGroupWithMetaAndUID(meta *Meta, uid string) diag.Diagnostics {
	r := &instanceGroupResource{meta: meta}
	var body k0rdent.InstanceGroupScaleRequest
	pools := derefOrNil(body.NodePools)
	entry := zeroElem(pools)
	entry.NodePool, entry.Size = "workers", 3
	pools = append(pools, entry)
	body.NodePools = &pools
	return r.scaleOnce(context.Background(), clusterTarget{region: "test", project: "test"}, "g1", uid, body)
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
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			posts++
			if posts == 1 {
				w.WriteHeader(http.StatusConflict)
				if _, err := io.WriteString(w, settlingBody); err != nil {
					t.Errorf("write: %v", err)
				}
				return
			}
		}
		body := `{"id":"g1","clusterType":"/v1/regions/test/compute/cluster-types/t","uid":"` + otherUpdateUID +
			`","state":"active","nodePools":[{"nodePool":"workers","desiredCount":2}]}`
		if _, err := io.WriteString(w, body); err != nil {
			t.Errorf("write: %v", err)
		}
	}))
	defer server.Close()

	var body k0rdent.InstanceGroupScaleRequest
	if err := json.Unmarshal([]byte(`{"nodePools":[{"nodePool":"workers","size":3}]}`), &body); err != nil {
		t.Fatal(err)
	}
	r := &instanceGroupResource{meta: testClusterMeta(t, server.URL, time.Minute)}
	diags := r.scaleOnce(context.Background(), clusterTarget{region: "test", project: "test"}, "g1", heldUpdateUID, body)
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
		if reads.Add(1) > 1 {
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
		{name: "404", code: http.StatusNotFound, wantPosts: 1, wantReads: 2, wantError: "disappeared"},
		{name: "500", code: http.StatusInternalServerError, wantPosts: 1, wantReads: 2, wantError: "the infrastructure service did not answer"},
		{name: "502", code: http.StatusBadGateway, wantPosts: 2, wantReads: 3},
		{name: "504", code: http.StatusGatewayTimeout, wantPosts: 2, wantReads: 3},
		{name: "403", code: http.StatusForbidden, wantPosts: 1, wantReads: 2, wantError: "the infrastructure service did not answer"},
		{name: "429", code: http.StatusTooManyRequests, wantPosts: 1, wantReads: 2, wantError: "the infrastructure service did not answer"},
		{name: "503", code: http.StatusServiceUnavailable, wantPosts: 2, wantReads: 3},
		{name: "dropped connection", drop: true, wantPosts: 2, wantReads: 3},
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
		if tc.drop && req.Method == http.MethodGet && reads.Load() == 1 {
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
		if r.Method == http.MethodPost && posts.Add(1) == 1 {
			w.WriteHeader(http.StatusConflict)
			body = settlingBody
		} else if r.Method == http.MethodGet && reads.Add(1) == 2 && !tc.drop {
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
		if r.Method == http.MethodPost && posts.Add(1) == 1 {
			w.WriteHeader(http.StatusConflict)
			body = settlingBody
		} else if r.Method == http.MethodGet && reads.Add(1) == 1 {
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
	if diags.HasError() || posts.Load() != 2 || reads.Load() != 2 {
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
	r := &instanceGroupResource{meta: meta}
	diags := r.scaleOnce(t.Context(), clusterTarget{region: "test", project: "test"}, "g1", tc.expectedUID, body)
	if posts != 1 || reads != 1 || diags.HasError() == tc.succeeded {
		t.Fatalf("posts=%d reads=%d, want one of each, success=%t: %s", posts, reads, tc.succeeded, diagText(diags))
	}
	if !tc.succeeded && !strings.Contains(diagText(diags), "Request id: req-scale") {
		t.Errorf("the refusal lost its request ID: %s", diagText(diags))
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
	r := &instanceGroupResource{meta: meta}
	var body k0rdent.InstanceGroupScaleRequest
	text := diagText(r.scaleOnce(context.Background(), clusterTarget{region: "test", project: "test"}, "g1", "", body))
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
				"id": "g1", "clusterType": "/v1/regions/test/compute/cluster-types/t", "state": "active",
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
	for _, unwanted := range []string{"binding scope .", "the  limit", "at most 0", "under the limit"} {
		if strings.Contains(text, unwanted) {
			t.Errorf("diagnostic has %q:\n%s", unwanted, text)
		}
	}
	for _, want := range []string{"requested 2, admissible 0", "No increase fits"} {
		if !strings.Contains(text, want) {
			t.Errorf("diagnostic lacks %q:\n%s", want, text)
		}
	}
}

// Retrying a quota refusal unchanged gets the same answer, so it is reported
// at once, with the numbers needed to fit.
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
		"RESERVATION_RELEASED":       "-replace",
		"RESERVATION_DRIFTED":        "administrator",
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

// poolValue is a node_pool map for the instance group schema.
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

	r := &instanceGroupResource{meta: testClusterMeta(t, server.URL, time.Minute)}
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
	r := &instanceGroupResource{meta: meta}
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
	r := &instanceGroupResource{meta: testClusterMeta(t, server.URL, time.Minute)}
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
	scaled, diags := r.scaleUp(t.Context(), clusterTarget{region: "test", project: "test"}, "g1", plan, state)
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
	r := &instanceGroupResource{meta: testClusterMeta(t, server.URL, time.Minute)}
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
	scaled, diags := r.scaleUp(context.Background(), clusterTarget{region: "test", project: "test"}, "g1", plan, state)
	text := diagText(diags)
	if scaled || posts.Load() != 0 || !diags.HasError() || !strings.Contains(text, `has no pool "cpu-workers"`) ||
		!strings.Contains(text, `"workers"`) {
		t.Errorf("scaled=%v posts=%d diags=%s", scaled, posts.Load(), text)
	}
}
