package provider

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func scaleServer(t *testing.T, conflict string, conflicts int32) (*httptest.Server, *atomic.Int32) {
	return scaleServerIn(t, "active", conflict, conflicts)
}

func scaleServerIn(t *testing.T, state, conflict string, conflicts int32) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var posts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost && posts.Add(1) <= conflicts {
			w.WriteHeader(http.StatusConflict)
			if _, err := w.Write([]byte(conflict)); err != nil {
				t.Errorf("write: %v", err)
			}
			return
		}
		body := map[string]any{"id": "c1", "clusterType": "/v1/regions/test/compute/cluster-types/t", "state": state}
		if err := json.NewEncoder(w).Encode(body); err != nil {
			t.Errorf("write: %v", err)
		}
	}))
	t.Cleanup(server.Close)
	return server, &posts
}

// "Retry shortly; the same request is then admitted." Without the retry, an
// apply that grows one pool and shrinks another fails on its second request.
func TestScaleRetriesTheConflictWithNoReason(t *testing.T) {
	server, posts := scaleServer(t, `{"error":{"code":409,"message":"settling"}}`, 2)
	r := &clusterResource{meta: testClusterMeta(t, server.URL, time.Minute)}
	diags := r.scaleOnce(context.Background(), heldTestCluster(r, ""), k0rdent.ClusterScaleRequest{})
	if diags.HasError() || posts.Load() != 3 {
		t.Errorf("posts=%d diags=%v", posts.Load(), diags.Errors())
	}
}

// API v1.4 names that window CONFLICT_STATE, and it can take more than one
// resend to close: each is sent while the cluster reads `active`.
func TestScaleRetriesARepeatedConflictState(t *testing.T) {
	server, posts := scaleServer(t, `{"error":{"code":409,"message":"settling","reason":"CONFLICT_STATE"}}`, 2)
	r := &clusterResource{meta: testClusterMeta(t, server.URL, time.Minute)}
	diags := r.scaleOnce(context.Background(), heldTestCluster(r, ""), k0rdent.ClusterScaleRequest{})
	if diags.HasError() || posts.Load() != 3 {
		t.Errorf("posts=%d diags=%v", posts.Load(), diags.Errors())
	}
}

// A refusal with a reason is the answer, not a window to wait out.
func TestScaleReportsAQuotaRefusalAtOnce(t *testing.T) {
	server, posts := scaleServer(t, `{"error":{"code":409,"message":"over quota","reason":"QUOTA_EXCEEDED"}}`, 100)
	r := &clusterResource{meta: testClusterMeta(t, server.URL, time.Minute)}
	diags := r.scaleOnce(context.Background(), heldTestCluster(r, ""), k0rdent.ClusterScaleRequest{})
	if !diags.HasError() || posts.Load() != 1 {
		t.Errorf("posts=%d diags=%v", posts.Load(), diags.Errors())
	}
}

// The same reason-less 409 on a failed cluster is not a window: retrying it
// held an apply for the whole update timeout.
func TestScaleReportsAConflictOnAFailedClusterAtOnce(t *testing.T) {
	server, posts := scaleServerIn(t, "failed", `{"error":{"code":409,"message":"not scalable"}}`, 100)
	r := &clusterResource{meta: testClusterMeta(t, server.URL, time.Minute)}
	diags := r.scaleOnce(context.Background(), heldTestCluster(r, ""), k0rdent.ClusterScaleRequest{})
	if !diags.HasError() || posts.Load() != 1 {
		t.Errorf("posts=%d diags=%v", posts.Load(), diags.Errors())
	}
}

// A Ctrl-C while the scale is being waited out is reported as the interrupt,
// not as the platform's last refusal.
func TestScaleInterruptedWhileRefusedSaysSo(t *testing.T) {
	server, posts := scaleServer(t, `{"error":{"code":409,"message":"settling"}}`, 1000)
	r := &clusterResource{meta: testClusterMeta(t, server.URL, time.Minute)}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	go func() {
		tick := time.NewTicker(time.Millisecond)
		defer tick.Stop()
		for posts.Load() < 2 {
			select {
			case <-tick.C:
			case <-ctx.Done():
				return
			}
		}
		cancel()
	}()
	text := diagText(r.scaleOnce(ctx, heldTestCluster(r, ""), k0rdent.ClusterScaleRequest{}))
	if got := posts.Load(); got < 2 {
		t.Fatalf("scale sent %d requests, want a retry before the interrupt", got)
	}
	if !strings.Contains(text, "interrupted") {
		t.Errorf("an interrupted scale reads as a refusal:\n%s", text)
	}
}

func TestScaleOutcomeMatchesItsOperation(t *testing.T) {
	t.Parallel()
	up, down := poolChanges(map[string]int{"workers": 3, "services": 1}, map[string]int{"workers": 2, "services": 2})
	for _, tc := range []struct {
		name, readExecution, status string
		nodes                       int
		wantError                   bool
		omitWriteOperation          bool
	}{
		{"own timeout", "scale-1", "failed", 2, true, false},
		{"later timeout", "scale-2", "failed", 2, false, false},
		{"success", "scale-1", "succeeded", 3, false, false},
		{"ID-less response and later cancellation", "scale-2", "cancelled", 3, false, true},
		{"ID-less response with unconfirmed size", "scale-2", "cancelled", 2, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, posts := scaleResultServer(t, tc.readExecution, tc.status, tc.omitWriteOperation, tc.nodes)
			resource := &clusterResource{meta: testClusterMeta(t, server.URL, time.Minute)}
			requests := []k0rdent.ClusterScaleRequest{up}
			if tc.wantError {
				requests = append(requests, down)
			}
			diags := resource.scaleEach(t.Context(), heldTestCluster(resource, ""), requests...)
			if got := posts.Load(); got != 1 || diags.HasError() != tc.wantError {
				t.Fatalf("scale writes = %d, want 1, errors = %v, want error %t", got, diags.Errors(), tc.wantError)
			}
			if tc.wantError && !strings.Contains(diagText(diags), "2 node(s) in `workers` (requested 3)") {
				t.Errorf("scale diagnostic lacks observed and requested counts: %s", diagText(diags))
			}
		})
	}
}

func scaleResultServer(t *testing.T, execution, status string, omitWriteOperation bool, nodes int) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var posts atomic.Int32
	op := map[string]string{"executionId": execution, "status": status}
	if status == "failed" {
		op["reason"] = "TIMEOUT"
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch {
		case req.Method == http.MethodPost:
			posts.Add(1)
			reply := map[string]any{"id": "c1", "state": "scaling"}
			if !omitWriteOperation {
				reply["operation"] = map[string]string{"executionId": "scale-1", "status": "running"}
			}
			writeTestJSON(t, w, http.StatusOK, reply)
		case strings.Contains(req.URL.Path, "/runtime/events"):
			writeTestJSON(t, w, http.StatusOK, map[string]any{"events": []any{}})
		default:
			writeTestJSON(t, w, http.StatusOK, map[string]any{
				"id": "c1", "state": "active", "operation": op,
				"nodePools": []map[string]any{{"id": "workers", "nodeCount": nodes}},
			})
		}
	}))
	t.Cleanup(server.Close)
	return server, &posts
}

func TestAScaleRefusedUnderAnotherUIDIsNotSentAgain(t *testing.T) {
	const held, other = "00000000-0000-4000-8000-000000000009", "00000000-0000-4000-8000-000000000123"
	api := &upgradeAPI{bound: 1, state: "active", workers: 2, settlingScales: 1, settlingScaleBody: conflictV13(""),
		uidAt: func(int) string { return other }}
	r := &clusterResource{meta: testClusterMeta(t, api.serve(t).URL, time.Minute)}
	up, _ := poolChanges(map[string]int{"workers": 3}, map[string]int{"workers": 2})
	diags := r.scaleEach(context.Background(), heldTestCluster(r, held), up)
	if got := fmt.Sprint(api.calls); !diags.HasError() || got != "[scale 3]" {
		t.Errorf("calls = %s, want one refused scale; diagnostics:\n%s", got, diagText(diags))
	}
}

func TestAClusterWriteAnsweredWithoutAClusterSaysSo(t *testing.T) {
	for name, write := range map[string]func(*clusterResource) diag.Diagnostics{
		"scale": func(r *clusterResource) diag.Diagnostics {
			return r.scaleOnce(context.Background(), heldTestCluster(r, ""), k0rdent.ClusterScaleRequest{})
		},
		"storage raise": func(r *clusterResource) diag.Diagnostics {
			return r.raiseStorage(context.Background(), heldTestCluster(r, ""), types.Int64Value(250),
				func(context.Context) error { return nil })
		},
	} {
		t.Run(name, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				w.WriteHeader(http.StatusNoContent)
			}))
			t.Cleanup(server.Close)
			text := diagText(write(&clusterResource{meta: testClusterMeta(t, server.URL, time.Minute)}))
			if !strings.Contains(text, "answered 204 No Content with no cluster") || requests.Load() != 1 {
				t.Errorf("%d requests, diagnostics:\n%s", requests.Load(), text)
			}
		})
	}
}

const refusedClusterScaleUID = "00000000-0000-4000-8000-0000000000c1"

type refusedClusterScaleCase struct {
	name, state, pools, request, held string
	settled                           string
	succeeded                         bool
}

func TestClusterScaleConfirmsARefusedSize(t *testing.T) {
	const workersAtTarget = `{"id":"workers","nodeCount":3}`
	const twoPools = `{"nodePools":[{"id":"workers","nodeCount":3},{"id":"services","nodeCount":1}]}`
	for _, tc := range []refusedClusterScaleCase{
		{name: "settled size matches", state: "active", pools: workersAtTarget, succeeded: true},
		{name: "settled size differs", state: "active", pools: `{"id":"workers","nodeCount":2}`},
		{name: "requested pool absent", state: "active", pools: `{"id":"other","nodeCount":3}`},
		{name: "scale still moving the pool", state: "updating",
			pools: `{"id":"workers","nodeCount":3,"progress":{"servers":{"acquiring":0,"deprovisioning":0,"failed":0,"provisioned":2,"provisioning":0,"releasing":1,"total":2}}}`},
		{name: "size already held while updating", state: "updating", succeeded: true,
			pools: `{"id":"workers","nodeCount":3,"progress":{"servers":{"acquiring":0,"deprovisioning":0,"failed":0,"provisioned":3,"provisioning":0,"releasing":0,"total":3}}}`},
		{name: "another write moving the pool elsewhere", state: "updating",
			pools: `{"id":"workers","nodeCount":3,"targetNodeCount":5}`, settled: `{"id":"workers","nodeCount":5}`},
		{name: "cluster has failed", state: "failed", pools: workersAtTarget},
		{name: "UID differs", state: "active", pools: workersAtTarget, held: "00000000-0000-4000-8000-0000000000c2"},
		{name: "both pools match", state: "active", request: twoPools, held: refusedClusterScaleUID, succeeded: true,
			pools: workersAtTarget + `,{"id":"services","nodeCount":1}`},
		{name: "second pool differs", state: "active", request: twoPools, held: refusedClusterScaleUID,
			pools: workersAtTarget + `,{"id":"services","nodeCount":2}`},
	} {
		t.Run(tc.name, func(t *testing.T) { checkRefusedClusterScale(t, tc) })
	}
}

func checkRefusedClusterScale(t *testing.T, tc refusedClusterScaleCase) {
	t.Helper()
	const refusal = `{"error":{"code":422,"message":"pool workers is already at 3; there is nothing to scale","requestId":"req-scale"}}`
	var posts, reads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		body := refusal
		if req.Method == http.MethodPost {
			posts.Add(1)
			w.WriteHeader(http.StatusUnprocessableEntity)
		} else {
			state, pools := tc.state, tc.pools
			if reads.Add(1) > 1 && state == "updating" {
				state, pools = "active", cmp.Or(tc.settled, tc.pools)
			}
			body = `{"id":"c1","clusterType":"/v1/regions/test/compute/cluster-types/t","uid":"` + refusedClusterScaleUID +
				`","state":"` + state + `","nodePools":[` + pools + `]}`
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Errorf("write scale fixture: %v", err)
		}
	}))
	t.Cleanup(server.Close)
	request := cmp.Or(tc.request, `{"nodePools":[{"id":"workers","nodeCount":3}]}`)
	var body k0rdent.ClusterScaleRequest
	if err := json.Unmarshal([]byte(request), &body); err != nil {
		t.Fatal(err)
	}
	r := &clusterResource{meta: testClusterMeta(t, server.URL, time.Minute)}
	ctx := trackSent(t.Context())
	diags := r.scaleOnce(ctx, heldTestCluster(r, tc.held), body)
	if posts.Load() != 1 || diags.HasError() == tc.succeeded {
		t.Fatalf("posts=%d reads=%d, want one scale, success=%t: %s", posts.Load(), reads.Load(), tc.succeeded, diagText(diags))
	}
	if written := writtenSoFar(ctx); written != "Nothing was written." {
		t.Errorf("a refused scale counts as written: %s", written)
	}
	if !tc.succeeded && !strings.Contains(diagText(diags), "Request id: req-scale") {
		t.Errorf("the refusal lost its request ID: %s", diagText(diags))
	}
}
