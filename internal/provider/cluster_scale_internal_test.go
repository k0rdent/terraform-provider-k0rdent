package provider

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func scaleServer(t *testing.T, conflict string, conflicts int32) (*httptest.Server, *atomic.Int32) {
	return scaleServerIn(t, "active", conflict, conflicts)
}

func scaleServerIn(t *testing.T, state, conflict string, conflicts int32) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var posts atomic.Int32
	var busySeen atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost && posts.Add(1) <= conflicts {
			w.WriteHeader(http.StatusConflict)
			if _, err := w.Write([]byte(conflict)); err != nil {
				t.Errorf("write: %v", err)
			}
			return
		}
		observed := state
		if posts.Load() == 0 || posts.Load() > conflicts || posts.Load() == 1 && (state == "creating" || state == "updating") && busySeen.Swap(true) {
			observed = "active"
		}
		body := map[string]any{"id": "c1", "uid": identityHeld, "clusterType": "/v1/regions/test/compute/cluster-types/t", "state": observed}
		if err := json.NewEncoder(w).Encode(body); err != nil {
			t.Errorf("write: %v", err)
		}
	}))
	t.Cleanup(server.Close)
	return server, &posts
}

func scaleFromZeroServer(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var posts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if req.Method == http.MethodPost {
			posts.Add(1)
		}
		if err := json.NewEncoder(w).Encode(map[string]any{
			"id": "c1", "uid": identityHeld, "state": "active",
			"nodePools": []map[string]any{{"id": "workers", "nodeCount": posts.Load()}},
		}); err != nil {
			t.Errorf("write scale response: %v", err)
		}
	}))
	t.Cleanup(server.Close)
	return server, &posts
}

func TestProviderAPIVersionControlsEmptyPoolScale(t *testing.T) {
	t.Run("earlier release candidate refuses", func(t *testing.T) { checkAffectedAliasRefusesZeroScale(t, "v1.3.1-rc.1") })
	t.Run("fixed alias sends", func(t *testing.T) { checkFixedAliasScalesFromZero(t, "v1.4.0") })
	t.Run("affected alias refuses", func(t *testing.T) { checkAffectedAliasRefusesZeroScale(t, "v1.3.1-rc.4") })
}

func emptyPoolScaleUpdate(t *testing.T, configured string) (*clusterUpdate, *atomic.Int32) {
	t.Helper()
	server, posts := scaleFromZeroServer(t)
	settings, resolveDiags := resolveSettings(blockValues{Endpoint: server.URL, APIVersion: configured},
		envMap(saEnv(map[string]string{EnvVar(envAPIVersion): "v1.3.1-rc.4"})))
	if resolveDiags.HasError() {
		t.Fatalf("resolve provider alias: %v", resolveDiags.Errors())
	}
	r := withMeta(&clusterResource{}, testClusterMeta(t, server.URL, time.Minute))
	r.meta.apiVersion = settings.apiVersion
	pools := func(count int64) types.Map {
		value, diags := types.MapValueFrom(context.Background(), clusterNodePoolObjectType(),
			map[string]clusterNodePoolModel{"workers": {
				NodeCount:       types.Int64Value(count),
				Labels:          types.MapNull(types.StringType),
				Taints:          types.ListNull(nodeTaintObjectType()),
				EffectiveTaints: types.ListNull(nodeTaintObjectType()),
			}})
		if diags.HasError() {
			t.Fatalf("build node pools: %v", diags.Errors())
		}
		return value
	}
	return &clusterUpdate{r: r, plan: clusterModel{NodePool: pools(1)}, observed: clusterModel{NodePool: pools(0)}}, posts
}

func checkFixedAliasScalesFromZero(t *testing.T, configured string) {
	t.Helper()
	update, posts := emptyPoolScaleUpdate(t, configured)
	var guardDiags diag.Diagnostics
	if update.refuseEmptyPoolScale(context.Background(), &guardDiags) {
		t.Fatalf("refused = true, want false for API version %q: %s", update.r.meta.apiVersion, diagText(guardDiags))
	}
	up, _ := poolChanges(map[string]int{"workers": 1}, map[string]int{"workers": 0})
	h := heldTestCluster(update.r, identityHeld)
	_, _, diags := update.r.scaleEach(clusterWriteContext(context.Background(), h), h, up)
	if diags.HasError() || posts.Load() != 1 {
		t.Errorf("posts = %d, diagnostics = %s, want one scale from zero", posts.Load(), diagText(diags))
	}
}

func checkAffectedAliasRefusesZeroScale(t *testing.T, configured string) {
	t.Helper()
	update, posts := emptyPoolScaleUpdate(t, configured)
	var diags diag.Diagnostics
	if !update.refuseEmptyPoolScale(context.Background(), &diags) {
		t.Fatalf("scale was not refused for API version %q", update.r.meta.apiVersion)
	}
	if posts.Load() != 0 || !strings.Contains(diagText(diags), emptyPoolScaleSummary) {
		t.Errorf("posts = %d, diagnostics = %s, want a refusal before sending", posts.Load(), diagText(diags))
	}
}

// "Retry shortly; the same request is then admitted." Without the retry, an
// apply that grows one pool and shrinks another fails on its second request.
func TestScaleRetriesTheConflictWithNoReason(t *testing.T) {
	server, posts := scaleServer(t, `{"error":{"code":409,"message":"settling"}}`, 2)
	r := withMeta(&clusterResource{}, testClusterMeta(t, server.URL, time.Minute))
	h := heldTestCluster(r, identityHeld)
	_, _, diags := r.scaleOnce(clusterWriteContext(context.Background(), h), h, k0rdent.ClusterScaleRequest{})
	if diags.HasError() || posts.Load() != 3 {
		t.Errorf("posts=%d diags=%v", posts.Load(), diags.Errors())
	}
}

// API v1.4 names that window CONFLICT_STATE, and it can take more than one
// resend to close: each is sent while the cluster reads `active`.
func TestScaleRetriesARepeatedConflictState(t *testing.T) {
	server, posts := scaleServer(t, `{"error":{"code":409,"message":"settling","reason":"CONFLICT_STATE"}}`, 2)
	r := withMeta(&clusterResource{}, testClusterMeta(t, server.URL, time.Minute))
	h := heldTestCluster(r, identityHeld)
	_, _, diags := r.scaleOnce(clusterWriteContext(context.Background(), h), h, k0rdent.ClusterScaleRequest{})
	if diags.HasError() || posts.Load() != 3 {
		t.Errorf("posts=%d diags=%v", posts.Load(), diags.Errors())
	}
}

// A refusal with a reason is the answer, not a window to wait out.
func TestScaleReportsAQuotaRefusalAtOnce(t *testing.T) {
	server, posts := scaleServer(t, `{"error":{"code":409,"message":"over quota","reason":"QUOTA_EXCEEDED"}}`, 100)
	r := withMeta(&clusterResource{}, testClusterMeta(t, server.URL, time.Minute))
	h := heldTestCluster(r, identityHeld)
	_, _, diags := r.scaleOnce(clusterWriteContext(context.Background(), h), h, k0rdent.ClusterScaleRequest{})
	if !diags.HasError() || posts.Load() != 1 {
		t.Errorf("posts=%d diags=%v", posts.Load(), diags.Errors())
	}
}

// The same reason-less 409 on a failed cluster is not a window: retrying it
// held an apply for the whole update timeout.
func TestScaleReportsAConflictOnAFailedClusterAtOnce(t *testing.T) {
	server, posts := scaleServerIn(t, "failed", `{"error":{"code":409,"message":"not scalable"}}`, 100)
	r := withMeta(&clusterResource{}, testClusterMeta(t, server.URL, time.Minute))
	h := heldTestCluster(r, identityHeld)
	_, _, diags := r.scaleOnce(clusterWriteContext(context.Background(), h), h, k0rdent.ClusterScaleRequest{})
	if !diags.HasError() || posts.Load() != 1 {
		t.Errorf("posts=%d diags=%v", posts.Load(), diags.Errors())
	}
}

// A Ctrl-C while the scale is being waited out is reported as the interrupt,
// not as the platform's last refusal.
func TestScaleInterruptedWhileRefusedSaysSo(t *testing.T) {
	server, posts := scaleServer(t, `{"error":{"code":409,"message":"settling"}}`, 1000)
	r := withMeta(&clusterResource{}, testClusterMeta(t, server.URL, time.Minute))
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
	h := heldTestCluster(r, identityHeld)
	_, _, diags := r.scaleOnce(clusterWriteContext(ctx, h), h, k0rdent.ClusterScaleRequest{})
	text := diagText(diags)
	if got := posts.Load(); got < 2 {
		t.Fatalf("scale sent %d requests, want a retry before the interrupt", got)
	}
	if !strings.Contains(text, "interrupted") {
		t.Errorf("an interrupted scale reads as a refusal:\n%s", text)
	}
}

func TestScaleOutcomeDoesNotBranchOnDiagnosticCopy(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "cluster_scale_outcome.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "addObservedScaleOutcomeError" {
			continue
		}
		checkScaleOutcomeComparisons(t, fn.Body)
		return
	}
	t.Fatal("scale outcome formatter not found")
}

func checkScaleOutcomeComparisons(t *testing.T, body *ast.BlockStmt) {
	t.Helper()
	for node := range ast.Preorder(body) {
		comparison, ok := node.(*ast.BinaryExpr)
		if !ok || comparison.Op != token.EQL {
			continue
		}
		for _, operand := range []ast.Expr{comparison.X, comparison.Y} {
			if name, ok := operand.(*ast.Ident); ok && name.Name == "summary" {
				t.Error("diagnostic copy selects the diagnostic detail")
			}
		}
	}
}

func TestScaleOutcomeMatchesItsOperation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, readExecution, status string
		nodes                       int
		wantError                   bool
		omitWriteOperation          bool
	}{
		{"own timeout", "scale-1", "failed", 2, true, false},
		{"own cancellation", "scale-1", "cancelled", 2, true, false},
		{"later timeout", "scale-2", "failed", 2, false, false},
		{"later cancellation", "scale-2", "cancelled", 2, false, false},
		{"success", "scale-1", "succeeded", 3, false, false},
		{"ID-less response and later cancellation", "scale-2", "cancelled", 3, false, true},
		{"ID-less response with unconfirmed size", "scale-2", "cancelled", 2, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resource, posts := scaleResultResource(t, tc.readExecution, tc.status, tc.omitWriteOperation, tc.nodes)
			requests := scaleOutcomeRequests(tc.wantError)
			h := heldTestCluster(resource, identityHeld)
			failed, _, diags := resource.scaleEach(clusterWriteContext(t.Context(), h), h, requests...)
			if got := posts.Load(); got != 1 || diags.HasError() != tc.wantError {
				t.Fatalf("scale writes = %d, want 1, errors = %v, want error %t", got, diags.Errors(), tc.wantError)
			}
			if got, want := failed != nil, tc.wantError && !tc.omitWriteOperation; got != want {
				t.Errorf("returned a failed scale for state = %t, want %t", got, want)
			}
			if tc.wantError && !strings.Contains(diagText(diags), "2 node(s) in `workers` (requested 3)") {
				t.Errorf("scale diagnostic lacks observed and requested counts: %s", diagText(diags))
			}
		})
	}
}

func scaleOutcomeRequests(wantError bool) []k0rdent.ClusterScaleRequest {
	up, down := poolChanges(map[string]int{"workers": 3, "services": 1}, map[string]int{"workers": 2, "services": 2})
	if wantError {
		// Queue a second write so the post count proves the first error stopped the scale.
		return []k0rdent.ClusterScaleRequest{up, down}
	}
	return []k0rdent.ClusterScaleRequest{up}
}

func TestClusterUpdateRecordsThePoolsAfterAFailedScale(t *testing.T) {
	t.Parallel()
	pools := func(workers int64) types.Map {
		return clusterPoolMap(t, map[string]attr.Value{
			"workers": types.Int64Value(workers), "services": types.Int64Value(4),
		})
	}
	value := func(workers int64) tftypes.Value {
		t.Helper()
		raw, err := pools(workers).ToTerraformValue(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	prior, schema := testValue(t, &clusterResource{}, existingCluster(map[string]tftypes.Value{"node_pool": value(1), "state": str("active"), "uid": str(identityHeld)}))
	plan, _ := testValue(t, &clusterResource{}, existingCluster(map[string]tftypes.Value{"node_pool": value(3)}))
	for _, tc := range []struct {
		name, status, reason, summary string
		kept                          int64
	}{
		{"partial timeout", "failed", "TIMEOUT", "The scale timed out", 2},
		{"partial cancellation", "cancelled", "CANCELLED", "The scale was cancelled", 2},
		{"none joined", "failed", "TIMEOUT", "The scale timed out", 1},
		{"all joined but not ready", "failed", "TIMEOUT", "The scale timed out", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _ := scaleResultResource(t, "scale-1", tc.status, false, int(tc.kept))
			resp := resource.UpdateResponse{State: tfsdk.State{Raw: prior, Schema: schema.Schema}}
			r.Update(t.Context(), resource.UpdateRequest{
				State: resp.State, Plan: tfsdk.Plan{Raw: plan, Schema: schema.Schema},
			}, &resp)
			if errors := resp.Diagnostics.Errors(); len(errors) != 1 || errors[0].Summary() != tc.summary || !strings.Contains(errors[0].Detail(), tc.reason) {
				t.Fatalf("want a scale error with %s, got %s", tc.reason, diagText(resp.Diagnostics))
			}
			var got clusterModel
			if d := resp.State.Get(t.Context(), &got); d.HasError() {
				t.Fatal(d)
			}
			if want := pools(tc.kept); !got.NodePool.Equal(want) {
				t.Errorf("node_pool = %v, want %v", got.NodePool, want)
			}
		})
	}
}

func TestScaleReportsTheOperationReasonAndMessage(t *testing.T) {
	t.Parallel()
	up, _ := poolChanges(map[string]int{"workers": 3}, map[string]int{"workers": 1})
	for _, tc := range []struct{ status, summary, reason, message string }{
		{"failed", "The scale timed out", "TIMEOUT", "Workers did not join in time."},
		{"cancelled", "The scale was cancelled", "CANCELLED", "Operator stopped the resize."},
	} {
		t.Run(tc.status, func(t *testing.T) {
			r, _ := scaleResultResource(t, "scale-1", tc.status, false, 2)
			h := heldTestCluster(r, identityHeld)
			_, _, diags := r.scaleOnce(clusterWriteContext(t.Context(), h), h, up)
			for _, want := range []string{tc.summary, tc.reason, tc.message} {
				if !diags.HasError() || !strings.Contains(diagText(diags), want) {
					t.Errorf("scale error lacks %q: %s", want, diagText(diags))
				}
			}
		})
	}
}

func TestScaleReportsARefusalAtTheUnchangedSize(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch {
		case req.Method == http.MethodPost:
			writeTestJSON(t, w, http.StatusOK, map[string]any{
				"id": "c1", "uid": identityHeld, "state": "scaling",
				"operation": map[string]string{"executionId": "scale-1", "status": "running"},
			})
		case strings.Contains(req.URL.Path, "/runtime/events"):
			writeTestJSON(t, w, http.StatusOK, map[string]any{"events": []any{}})
		default:
			writeTestJSON(t, w, http.StatusOK, map[string]any{
				"id": "c1", "uid": identityHeld, "state": "active",
				"operation": map[string]string{
					"executionId": "scale-1", "status": "failed", "reason": "INSUFFICIENT_CAPACITY",
					"message": "Scale-up failed, nothing changed: no GPU servers are available.",
				},
				"nodePools": []map[string]any{{"id": "workers", "nodeCount": 2}},
			})
		}
	}))
	t.Cleanup(server.Close)
	resource := withMeta(&clusterResource{}, testClusterMeta(t, server.URL, time.Minute))
	body := decodeInto[k0rdent.ClusterScaleRequest](t, `{"nodePools":[{"id":"workers","nodeCount":3}]}`)
	h := heldTestCluster(resource, identityHeld)
	_, _, diags := resource.scaleOnce(clusterWriteContext(t.Context(), h), h, body)
	text := diagText(diags)
	if !diags.HasError() {
		t.Fatal("an active cluster with a failed scale-up and an unchanged count produced no error")
	}
	for _, want := range []string{
		"The scale was refused", "INSUFFICIENT_CAPACITY", "no GPU servers are available",
		"2 node(s) in `workers` (requested 3)", "The next plan shows any remaining change.",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("scale diagnostic lacks %q:\n%s", want, text)
		}
	}
}

func scaleResultResource(t *testing.T, execution, status string, omitWriteOperation bool, nodes int) (*clusterResource, *atomic.Int32) {
	t.Helper()
	var posts atomic.Int32
	op := map[string]string{"executionId": execution, "status": status}
	switch status {
	case "failed":
		op["reason"] = "TIMEOUT"
		op["message"] = "Workers did not join in time."
		if nodes == 3 {
			op["message"] = "All workers joined but the cluster was not ready in time."
		}
	case "cancelled":
		op["reason"] = "CANCELLED"
		op["message"] = "Operator stopped the resize."
	}
	meta := testClusterMeta(t, "http://localhost", time.Minute)
	meta.Client = testHandlerClient(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch {
		case req.Method == http.MethodPost:
			posts.Add(1)
			reply := map[string]any{"id": "c1", "uid": identityHeld, "state": "scaling"}
			if !omitWriteOperation {
				reply["operation"] = map[string]string{"executionId": "scale-1", "status": "running"}
			}
			writeTestJSON(t, w, http.StatusOK, reply)
		case strings.HasSuffix(req.URL.Path, "/networking/vpcs"):
			writeTestJSON(t, w, http.StatusOK, map[string]any{"items": []any{}, "totalCount": 0})
		case strings.Contains(req.URL.Path, "/runtime/events"):
			writeTestJSON(t, w, http.StatusOK, map[string]any{"events": []any{}})
		default:
			count := nodes
			reply := map[string]any{"id": "c1", "uid": identityHeld, "state": "active", "clusterType": "/v1/regions/test/compute/cluster-types/test"}
			if posts.Load() == 0 {
				count = 1
			} else {
				reply["operation"] = op
			}
			reply["nodePools"] = []map[string]any{{"id": "workers", "nodeCount": count}, {"id": "services", "nodeCount": 4}}
			writeTestJSON(t, w, http.StatusOK, reply)
		}
	}))
	return withMeta(&clusterResource{}, meta), &posts
}

func TestAScaleRefusedUnderAnotherUIDIsNotSentAgain(t *testing.T) {
	const held, other = "00000000-0000-4000-8000-000000000009", "00000000-0000-4000-8000-000000000123"
	api := &upgradeAPI{bound: 1, state: "active", workers: 2, settlingScales: 1, settlingScaleBody: conflictV13(""),
		uidAt: func(n int) string {
			if n == 1 {
				return held
			}
			return other
		}}
	r := withMeta(&clusterResource{}, testClusterMeta(t, api.serve(t).URL, time.Minute))
	up, _ := poolChanges(map[string]int{"workers": 3}, map[string]int{"workers": 2})
	h := heldTestCluster(r, held)
	_, _, diags := r.scaleEach(clusterWriteContext(context.Background(), h), h, up)
	if got := fmt.Sprint(api.calls); !diags.HasError() || got != "[scale 3]" {
		t.Errorf("calls = %s, want one refused scale; diagnostics:\n%s", got, diagText(diags))
	}
}

func TestAClusterWriteAnsweredWithoutAClusterSaysSo(t *testing.T) {
	for name, write := range map[string]func(*clusterResource) diag.Diagnostics{
		"scale": func(r *clusterResource) diag.Diagnostics {
			h := heldTestCluster(r, identityHeld)
			_, _, diags := r.scaleOnce(clusterWriteContext(context.Background(), h), h, k0rdent.ClusterScaleRequest{})
			return diags
		},
		"storage raise": func(r *clusterResource) diag.Diagnostics {
			h := heldTestCluster(r, identityHeld)
			return r.raiseStorage(clusterWriteContext(context.Background(), h), h, types.Int64Value(250),
				func(context.Context) error { return nil })
		},
	} {
		t.Run(name, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.Method == http.MethodGet {
					writeJSON(w, map[string]any{"id": "c1", "state": "active", "uid": identityHeld})
					return
				}
				requests.Add(1)
				w.WriteHeader(http.StatusNoContent)
			}))
			t.Cleanup(server.Close)
			text := diagText(write(withMeta(&clusterResource{}, testClusterMeta(t, server.URL, time.Minute))))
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
		{name: "size changes before settlement", state: "updating", pools: workersAtTarget,
			settled: `{"id":"workers","nodeCount":2}`},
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
	var posts, reads atomic.Int32
	server := refusedScaleServer(t, tc, &posts, &reads)
	request := cmp.Or(tc.request, `{"nodePools":[{"id":"workers","nodeCount":3}]}`)
	var body k0rdent.ClusterScaleRequest
	if err := json.Unmarshal([]byte(request), &body); err != nil {
		t.Fatal(err)
	}
	r := withMeta(&clusterResource{}, testClusterMeta(t, server.URL, time.Minute))
	ctx := trackSent(t.Context())
	h := heldTestCluster(r, cmp.Or(tc.held, refusedClusterScaleUID))
	_, _, diags := r.scaleOnce(clusterWriteContext(ctx, h), h, body)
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

func refusedScaleServer(t *testing.T, tc refusedClusterScaleCase, posts, reads *atomic.Int32) *httptest.Server {
	t.Helper()
	const refusal = `{"error":{"code":422,"message":"pool workers is already at 3; there is nothing to scale","requestId":"req-scale"}}`

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		body := refusal
		if req.Method == http.MethodPost {
			posts.Add(1)
			w.WriteHeader(http.StatusUnprocessableEntity)
		} else {
			if posts.Load() == 0 {
				// Admit the request so the test reaches the 422 and its confirmation read.
				writeJSON(w, map[string]any{
					"id": "c1", "uid": cmp.Or(tc.held, refusedClusterScaleUID), "state": "active",
					"nodePools": []map[string]any{{"id": "workers", "nodeCount": 2}, {"id": "services", "nodeCount": 2}},
				})
				return
			}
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
	return server
}

func TestEmptyPoolScaleAffected(t *testing.T) {
	for version, want := range map[string]bool{
		"": true, "unknown": true, "v1": true, "1.3": true, "1.3.1-rc.02": true,
		"v1.3.0-rc.1": true, "v1.3.0": true, "1.3.1-rc.1": true,
		"1.3.1-rc.2": true, "v1.3.1-rc.3": true, "1.3.1-rc.4": true, "v1.3.1-rc.10": true,
		"v1.3.1": true, "1.3.1+build.1": true,
		"v1.3.2-alpha": true, "1.3.2-alpha.1": true, "v1.3.2-rc.0": true,
		"v1.3.2-rc0": true, "v1.3.2-RC.1": true, "v1.3.2-rc.1.extra": true,
		"v1.3.2-rc.1": false, "v1.3.2-rc.2": false, "v1.3.2-rc.10": false, "v1.3.2": false,
		"1.3.2-rc.1+build.1": false, "v1.3.3": false, "v1.3.12": false,
		"v1.4.0-dev": true, "1.4.0-dev+build.4": true,
		"v1.4.0-dev.1": true, "1.4.0-dev.4+build.7": true, "1.4.0-dev.9": true,
		"1.4.0-dev.10": false, "v1.4.0-dev.11": false, "1.4.1-dev.1": false,
		"1.4.0-rc.1": false, "v1.4.0": false,
	} {
		if got := EmptyPoolScaleAffected(version); got != want {
			t.Errorf("EmptyPoolScaleAffected(%q) = %v, want %v", version, got, want)
		}
	}
}

func TestEmptyPoolScaleGuard(t *testing.T) {
	for _, tc := range []struct {
		version string
		start   int
		block   bool
	}{
		{"", 0, true},
		{"invalid", 0, true},
		{"", 1, false},
		{"invalid", 1, false},
		{"v1.3.1", 0, true},
		{"1.3.1", 1, false},
		{"1.3.1-rc.1", 0, true},
		{"v1.3.0", 0, true},
		{"v1.4.0-dev.4", 0, true},
		{"v1.4.0-dev.4", 1, false},
		{"v1.4.0-dev.10", 0, false},
	} {
		t.Run(fmt.Sprintf("%s/from-%d", cmp.Or(tc.version, "missing"), tc.start), func(t *testing.T) {
			api := &upgradeAPI{bound: 1, state: "active", workers: tc.start}
			var writes []string
			r := scaleGuardResource(t, tc.version, api, &writes)
			prior := clusterValues(verRef(1), verRef(1), tc.start, "active")
			raw, schema := testValue(t, r, prior)
			state := tfsdk.State{Raw: raw, Schema: schema.Schema}
			plan := planPoolGrowth(t, r, state, 2)
			if plan.Diagnostics.HasError() || hasWarning(plan.Diagnostics, emptyPoolScaleSummary) != tc.block || len(writes) != 0 {
				t.Errorf("plan: %v, writes %v, want warning = %t and no writes", plan.Diagnostics, writes, tc.block)
			}
			resp := resource.UpdateResponse{State: state}
			r.Update(t.Context(), resource.UpdateRequest{State: state, Plan: plan.Plan}, &resp)
			if tc.block {
				checkPoolRefusal(t, tc.version, plan.Diagnostics, resp.Diagnostics, writes)
			} else if resp.Diagnostics.HasError() || api.workers != 2 {
				t.Errorf("apply: %v, writes %v, got %d workers, want 2", resp.Diagnostics, writes, api.workers)
			}
		})
	}
}

func TestEmptyPoolScaleGuardWithAnOmittedPreviouslyPositivePool(t *testing.T) {
	api := &upgradeAPI{bound: 1, state: "active", workers: 1, omitPoolsAt: 1}
	var writes []string
	r := scaleGuardResource(t, "v1.3.1", api, &writes)
	prior := clusterValues(verRef(1), verRef(1), 1, "active")
	raw, schema := testValue(t, r, prior)
	state := tfsdk.State{Raw: raw, Schema: schema.Schema}
	plan := planPoolGrowth(t, r, state, 2)
	if plan.Diagnostics.HasError() {
		t.Fatalf("plan: %v", plan.Diagnostics)
	}
	resp := resource.UpdateResponse{State: state}
	r.Update(t.Context(), resource.UpdateRequest{State: state, Plan: plan.Plan}, &resp)
	if !resp.Diagnostics.HasError() {
		t.Fatal("expected the missing count to block the update")
	}
	checkMissingPoolCount(t, []string{diagText(resp.Diagnostics)}, writes)
}

type sparseScaleCase struct {
	name       string
	workers    int
	omitted    bool
	refuses    bool
	losesCount bool
}

func TestEmptyPoolScaleGuardWithSparseState(t *testing.T) {
	for _, tc := range []sparseScaleCase{
		{name: "positive live count", workers: 2},
		{name: "zero live count", refuses: true},
		{name: "omitted from live reads", workers: 2, omitted: true, refuses: true},
	} {
		for _, version := range []string{"v1.3.1", "", "invalid"} {
			t.Run(cmp.Or(version, "missing")+"/"+tc.name, func(t *testing.T) {
				checkSparseScaleGuard(t, tc, version, true)
			})
			t.Run(cmp.Or(version, "missing")+"/"+tc.name+" with no saved pool key", func(t *testing.T) {
				checkSparseScaleGuard(t, tc, version, false)
			})
		}
	}
}

func TestSparseScaleLosesCountBeforeDispatch(t *testing.T) {
	for _, tc := range []sparseScaleCase{
		{name: "omitted", workers: 1, omitted: true, losesCount: true},
		{name: "zero", workers: 1, losesCount: true},
	} {
		for _, version := range []string{"v1.3.1", "", "invalid"} {
			t.Run(cmp.Or(version, "missing")+"/"+tc.name, func(t *testing.T) {
				checkSparseScaleGuard(t, tc, version, true)
			})
		}
	}
}

func sparseScaleAPI(t *testing.T, tc sparseScaleCase) *upgradeAPI {
	api := &upgradeAPI{bound: 1, state: "active", workers: tc.workers}
	if tc.omitted && !tc.losesCount {
		api.omitPoolsAt = 1
	}
	api.decorateRead = func(_ int, body map[string]any) {
		raw, present := body["nodePools"]
		pools, ok := raw.([]any)
		if present && !ok {
			t.Errorf("nodePools has type %T, want []any", raw)
			return
		}
		body["nodePools"] = append(pools, map[string]any{"id": "system", "nodeCount": 1})
		body["displayName"] = "old"
	}
	return api
}

func checkSparseScaleGuard(t *testing.T, tc sparseScaleCase, version string, savedKey bool) {
	t.Helper()
	api := sparseScaleAPI(t, tc)
	var writes []string
	p := scaleGuardProvider(t, version, api, &writes)
	poolType := tftypes.Map{ElementType: clusterPoolTFType()}
	cfg := clusterValues(verRef(1), "", 2, "")
	cfg[nameDisplayName] = str("old")
	cfg[nameNodePool] = tftypes.NewValue(poolType, map[string]tftypes.Value{"system": clusterPoolTFValue(1)})
	run := newProtocolRunWithProvider(t, "http://127.0.0.1", clusterResourceSuffix, cfg, nil, p)
	prior := withValues(t, run.config, map[string]tftypes.Value{"uid": str(identityHeld), "state": str("active")})
	prior, private := run.read(prior, nil)
	if pools := recoveryValue(t, prior, nameNodePool); !pools.Equal(cfg[nameNodePool]) {
		t.Fatalf("refreshed pools = %v, want only system", pools)
	}
	if savedKey {
		prior = withValues(t, prior, map[string]tftypes.Value{nameNodePool: tftypes.NewValue(poolType, map[string]tftypes.Value{
			"system": clusterPoolTFValue(1), "workers": clusterPoolTFValueWithoutCount(t),
		})})
	}

	cfg[nameNodePool] = tftypes.NewValue(poolType, map[string]tftypes.Value{
		"system": clusterPoolTFValue(1), "workers": clusterPoolTFValue(2),
	})
	if tc.refuses {
		cfg[nameDisplayName] = str("change while growing")
	}
	run.config = withValues(t, run.config, cfg)
	reads := api.clusterGET
	plan := run.plan(prior, private)
	checkSparseScalePlan(t, plan, writes, api.clusterGET-reads)
	counts := watchSparseReads(api, tc, &writes)
	result := run.apply(t.Context(), prior, plan)
	if tc.losesCount {
		t.Logf("workers on apply GETs before first write %v, writes %v", *counts, writes)
		if len(*counts) < 3 {
			t.Fatal("missing the changed worker count before dispatch")
		}
	}
	if tc.omitted {
		checkMissingPoolCount(t, diagnosticErrors(result.diags), writes)
		return
	}
	if tc.refuses || tc.losesCount {
		checkScaleRefusalWithoutWrites(t, diagnosticErrors(result.diags), writes)
		return
	}
	if errs := diagnosticErrors(result.diags); len(errs) != 0 || len(writes) != 0 {
		t.Fatalf("apply: %v, writes %v, want to record the existing pool without writes", errs, writes)
	}
	if pools := recoveryValue(t, result.state, nameNodePool); !pools.Equal(cfg[nameNodePool]) {
		t.Fatalf("applied pools = %v, want system at 1 and workers at 2", pools)
	}
}

func clusterPoolTFValueWithoutCount(t *testing.T) tftypes.Value {
	t.Helper()
	return withValues(t, clusterPoolTFValue(0), map[string]tftypes.Value{
		nameNodeCount: tftypes.NewValue(tftypes.Number, nil),
	})
}

func checkSparseScalePlan(t *testing.T, plan protoPlan, writes []string, reads int) {
	t.Helper()
	requireUnconfirmedCountWarning(t, plan.warnings)
	if strings.Contains(strings.Join(plan.warnings, "\n"), emptyPoolScaleSummary) || len(plan.replace) != 0 || len(writes) != 0 || reads != 0 {
		t.Fatalf("want an in-place plan without a zero-pool warning or cluster requests, got warnings %v, replacements %v, writes %v, reads %d", plan.warnings, plan.replace, writes, reads)
	}
}

func TestEmptyPoolScaleGuardAfterImportWithoutCounts(t *testing.T) {
	for _, version := range []string{"", "invalid", "v1.3.1"} {
		t.Run(cmp.Or(version, "missing"), func(t *testing.T) {
			var writes []string
			p := scaleGuardProvider(t, version, &upgradeAPI{bound: 1, state: "active", omitPoolsAt: 1}, &writes)
			cfg := clusterValues(verRef(1), "", 1, "")
			cfg["display_name"] = str("change while growing")
			run := newProtocolRunWithProvider(t, "http://127.0.0.1", clusterResourceSuffix, cfg, nil, p)
			state, private := importProtocolCluster(t, run, "test/test/c1")
			var pools map[string]tftypes.Value
			if err := recoveryValue(t, state, nameNodePool).As(&pools); err != nil || len(pools) != 0 {
				t.Fatalf("expected no imported pools, got %v: %v", pools, err)
			}
			plan := run.plan(state, private)
			requireUnconfirmedCountWarning(t, plan.warnings)
			apply := run.apply(t.Context(), state, plan)
			checkMissingPoolCount(t, diagnosticErrors(apply.diags), writes)

			if version == "" || version == "invalid" {
				checkImportedScaleAdvice(t, strings.Join(plan.warnings, " "), protoDiagText(apply.diags))
			}
		})
	}
}

func requireUnconfirmedCountWarning(t *testing.T, warnings []string) {
	t.Helper()
	text := strings.Join(warnings, "\n")
	if !strings.Contains(text, "Apply checks the live pool count") || strings.Contains(text, "replace the whole cluster") || strings.Contains(text, "Apply will refuse") {
		t.Errorf("expected a conditional warning without replacement advice, got %q", text)
	}
}

func TestEmptyPoolScaleGuardAfterImport(t *testing.T) {
	for _, version := range []string{"", "invalid", "v1.3.1"} {
		t.Run(cmp.Or(version, "missing"), func(t *testing.T) {
			var writes []string
			api := &upgradeAPI{bound: 1, state: "active", workers: 0}
			p := scaleGuardProvider(t, version, api, &writes)
			cfg := clusterValues(verRef(1), "", 1, "")
			cfg["display_name"] = str("change while growing")
			run := newProtocolRunWithProvider(t, "http://127.0.0.1", clusterResourceSuffix, cfg, nil, p)
			state, private := importProtocolCluster(t, run, "test/test/c1")
			if pools := recoveryValue(t, state, nameNodePool); !pools.Equal(workersValue(0)) {
				t.Fatalf("imported pools = %v, want workers at zero", pools)
			}
			plan := run.plan(state, private)
			requireImportedScaleWarning(t, plan.warnings)
			// The pool was recorded at import, but the apply reads omit it.
			api.omitPoolsAt = 1
			apply := run.apply(t.Context(), state, plan)
			checkMissingPoolCount(t, diagnosticErrors(apply.diags), writes)

			if version == "" || version == "invalid" {
				checkImportedScaleAdvice(t, strings.Join(plan.warnings, " "), protoDiagText(apply.diags))
			}
		})
	}
}

func scaleGuardProvider(t *testing.T, version string, api *upgradeAPI, writes *[]string) *protocolHandlerProvider {
	t.Helper()
	handler := api.handler(t)

	return &protocolHandlerProvider{
		t:          t,
		aiProvider: &aiProvider{version: "test", lookupEnv: envMap(saEnv(map[string]string{EnvVar("API_VERSION"): version}))},
		handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.Method != http.MethodGet {
				*writes = append(*writes, req.Method+" "+req.URL.Path)
			}
			handler.ServeHTTP(w, req)
		}),
	}
}

func requireImportedScaleWarning(t *testing.T, warnings []string) {
	t.Helper()
	if text := strings.Join(warnings, "\n"); !strings.Contains(text, emptyPoolScaleSummary) {
		t.Fatalf("want a warning for the imported pool at zero, got %s", text)
	}
}

func checkMissingPoolCount(t *testing.T, errs, writes []string) {
	t.Helper()
	if len(errs) != 1 || len(writes) != 0 {
		t.Fatalf("expected a missing count refusal before any write, got %v and writes %v", errs, writes)
	}
	text := errs[0]
	if !strings.Contains(text, "Cannot confirm the live pool count") || !strings.Contains(text, "workers") || !strings.Contains(text, "positive node count") {
		t.Errorf("missing pool count guidance: %s", text)
	}
	if strings.Contains(text, "replace") || strings.Contains(text, emptyPoolScaleSummary) {
		t.Errorf("treated a missing count as zero: %s", text)
	}
}

func checkScaleRefusalWithoutWrites(t *testing.T, errs, writes []string) {
	t.Helper()
	if len(errs) != 1 || !strings.Contains(errs[0], emptyPoolScaleSummary) || len(writes) != 0 {
		t.Errorf("apply: %v, writes %v, want refusal before any write", errs, writes)
	}
}

func checkImportedScaleAdvice(t *testing.T, plan, apply string) {
	t.Helper()
	for _, text := range []string{plan, apply} {
		if !strings.Contains(text, "K0RDENT_API_VERSION") || !strings.Contains(text, "positive node count") {
			t.Errorf("missing recovery advice: %s", text)
		}
	}
}

func scaleGuardResource(t *testing.T, version string, api *upgradeAPI, writes *[]string) *clusterResource {
	t.Helper()
	handler := api.handler(t)
	client, err := k0rdent.NewClientWithResponses("http://test.invalid", k0rdent.WithHTTPClient(doerFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodGet {
			*writes = append(*writes, req.Method+" "+req.URL.Path)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w.Result(), nil
	})))
	if err != nil {
		t.Fatal(err)
	}
	meta, configured := configure(t, nil, saEnv(map[string]string{EnvVar("API_VERSION"): version}))
	if configured.Diagnostics.HasError() || meta == nil {
		t.Fatalf("configure: %v", configured.Diagnostics)
	}
	meta.Client = client
	meta.Wait = waitConfig{Timeout: time.Second, Interval: time.Microsecond}
	r, ok := newClusterResource().(*clusterResource)
	if !ok {
		t.Fatal("expected a cluster resource")
	}
	r.meta = meta
	return r
}

func planPoolGrowth(t *testing.T, r *clusterResource, state tfsdk.State, nodes int) resource.ModifyPlanResponse {
	t.Helper()
	want := clusterValues(verRef(1), verRef(1), nodes, "")
	want["display_name"] = str("change while growing")
	raw, schema := testValue(t, r, want)
	plan := tfsdk.Plan{Raw: raw, Schema: schema.Schema}
	resp := resource.ModifyPlanResponse{Plan: plan}
	r.ModifyPlan(t.Context(), resource.ModifyPlanRequest{
		Config: tfsdk.Config{Raw: raw, Schema: schema.Schema}, Plan: plan, State: state,
	}, &resp)
	return resp
}

func checkPoolRefusal(t *testing.T, version string, plan, apply diag.Diagnostics, writes []string) {
	t.Helper()
	if errs := apply.Errors(); len(errs) != 1 || errs[0].Summary() != emptyPoolScaleSummary || len(writes) != 0 {
		t.Errorf("apply: %v, writes %v, want refusal before any write", apply, writes)
	}
	if version == "" || version == "invalid" {
		for _, ds := range []diag.Diagnostics{plan, apply} {
			if text := diagText(ds); !strings.Contains(text, "K0RDENT_API_VERSION") || !strings.Contains(text, "positive node count") {
				t.Errorf("missing recovery advice: %s", text)
			}
		}
	}
}

func watchSparseReads(api *upgradeAPI, tc sparseScaleCase, writes *[]string) *[]string {
	counts := &[]string{}
	if tc.losesCount {
		decorate := api.decorateRead
		api.decorateRead = func(bound int, body map[string]any) {
			if len(*writes) == 0 {
				// Admission fills the count missing from preflight. Dispatch reads again.
				switch {
				case len(*counts) == 0:
					delete(body, "nodePools")
					*counts = append(*counts, "omitted")
				case len(*counts) == 1:
					*counts = append(*counts, "1")
				case tc.omitted:
					delete(body, "nodePools")
					*counts = append(*counts, "omitted")
				default:
					body["nodePools"] = []any{map[string]any{"id": "workers", "nodeCount": 0}}
					*counts = append(*counts, "0")
				}
			}
			decorate(bound, body)
		}
	}

	return counts
}

func TestClusterReplacementSkipsScaleAdvice(t *testing.T) {
	var writes []string
	p := scaleGuardProvider(t, "v1.3.1", &upgradeAPI{bound: 1, state: "active", omitPoolsAt: 1}, &writes)
	cfg := clusterValues(verRef(1), "", 1, "")
	cfg["id"] = str("next")
	cfg[allowReplaceAttribute] = tftypes.NewValue(tftypes.Bool, true)
	run := newProtocolRunWithProvider(t, "http://127.0.0.1", clusterResourceSuffix, cfg, nil, p)
	state, private := importProtocolCluster(t, run, "test/test/c1")
	plan := run.plan(state, private)
	if len(plan.replace) == 0 {
		t.Fatal("expected the ID change to require replacement")
	}
	for _, warning := range plan.warnings {
		if strings.Contains(warning, "Apply checks the live pool count") || strings.Contains(warning, emptyPoolScaleSummary) {
			t.Errorf("replacement plan included scale advice: %s", warning)
		}
	}
}

func TestEmptyPoolScaleRechecksAfterRename(t *testing.T) {
	const lastRead = "could not confirm a positive count"
	for _, tc := range []struct {
		name     string
		changeAt int
		omit     bool
		want     string
	}{
		{"positive", 0, false, ""},
		{"omitted", 1, true, "Cannot confirm the live pool count"},
		{"zero", 1, false, emptyPoolScaleSummary},
		{"omitted before send", 2, true, `node pool "workers" changed since the plan`},
		{"zero before send", 2, false, lastRead},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var writes []string
			api := poolAfterRename(&writes, tc.changeAt, tc.omit)
			r := scaleGuardResource(t, "v1.3.1", api, &writes)
			prior := clusterValues(verRef(1), verRef(1), 1, "active")
			raw, schema := testValue(t, r, prior)
			state := tfsdk.State{Raw: raw, Schema: schema.Schema}
			plan := planPoolGrowth(t, r, state, 2)
			if plan.Diagnostics.HasError() || len(writes) != 0 {
				t.Fatalf("plan %v, writes %v", plan.Diagnostics, writes)
			}
			resp := resource.UpdateResponse{State: state}
			r.Update(t.Context(), resource.UpdateRequest{State: state, Plan: plan.Plan}, &resp)
			t.Logf("writes %v, diagnostics %v", writes, resp.Diagnostics)
			if len(writes) == 0 || !strings.HasPrefix(writes[0], "PATCH ") {
				t.Fatal("expected the rename before checking the new count")
			}
			checkResizeAfterRename(t, tc.want, writes, api.workers, resp.Diagnostics)
		})
	}
}

// The first read confirms the rename. The second checks the cluster before the scale request.
func poolAfterRename(writes *[]string, changeAt int, omit bool) *upgradeAPI {
	api := &upgradeAPI{bound: 1, state: "active", workers: 1}
	reads := 0
	api.decorateRead = func(_ int, body map[string]any) {
		if len(*writes) != 1 || changeAt == 0 {
			return
		}
		reads++
		if reads < changeAt {
			return
		}
		if omit {
			delete(body, "nodePools")
			return
		}
		body["nodePools"] = []any{map[string]any{"id": "workers", "nodeCount": 0}}
	}
	return api
}

func checkResizeAfterRename(t *testing.T, want string, writes []string, workers int, ds diag.Diagnostics) {
	t.Helper()
	if want == "" {
		if ds.HasError() || len(writes) != 2 || workers != 2 {
			t.Fatal("expected the confirmed pool to grow")
		}
		return
	}
	if !ds.HasError() || len(writes) != 1 || workers != 1 {
		t.Fatal("expected refusal before scaling")
	}
	text := diagText(ds)
	if !strings.Contains(text, want) || !strings.Contains(text, "The metadata update was sent") {
		t.Fatalf("expected %q and a partial update warning, got %s", want, text)
	}
}

func TestEmptyPoolScaleKeepsDrainSeparate(t *testing.T) {
	u := clusterUpdate{confirmedPoolCounts: map[string]int64{"workers": 1}}
	want := map[string]int{"workers": 2, "services": 0}
	have := map[string]int{"workers": 1, "services": 2}
	u.discardCarriedCounts(want, have)
	up, down := poolChanges(want, have)
	if len(up.NodePools) != 1 || up.NodePools[0].Id != "workers" || len(down.NodePools) != 1 || down.NodePools[0].Id != "services" {
		t.Fatalf("growth %v and drain %v must be separate", up, down)
	}
}

func TestEmptyPoolScaleFreshReadSupersedesOmission(t *testing.T) {
	var writes []string
	api := &upgradeAPI{bound: 1, state: "active", workers: 1}
	r := scaleGuardResource(t, "v1.3.1", api, &writes)
	u := clusterUpdate{r: r, h: heldTestCluster(r, identityHeld), confirmedPoolCounts: map[string]int64{}}
	u.plan.NodePool = clusterPoolMap(t, map[string]attr.Value{"workers": types.Int64Value(2)})
	u.observed.NodePool = clusterPoolMap(t, map[string]attr.Value{})
	var ds diag.Diagnostics
	if u.refuseEmptyPoolScale(t.Context(), &ds) || ds.HasError() || api.clusterGET == 0 || len(writes) != 0 {
		t.Fatalf("expected a positive read and no writes, got %d reads, %v, %v", api.clusterGET, writes, ds)
	}
}

// The platform can answer a valid token with a 403 naming no reason for a few
// seconds in the middle of a scale. The scale wait keeps polling through it.
func TestScaleWaitKeepsPollingThroughABriefForbidden(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		api := &briefForbiddenScaleAPI{t: t, answers: []string{"updating", "updating", "updating", "forbidden", "forbidden"}}
		meta := testClusterMeta(t, "http://localhost", time.Hour)
		meta.Wait.Interval = 10 * time.Second
		meta.Client = testHandlerClient(t, api)
		r := withMeta(&clusterResource{}, meta)
		h := heldTestCluster(r, identityHeld)
		_, _, diags := r.scaleOnce(clusterWriteContext(context.Background(), h), h, k0rdent.ClusterScaleRequest{})
		if diags.HasError() || api.posts != 1 || api.reads != 7 {
			t.Errorf("posts=%d reads=%d diags=%v", api.posts, api.reads, diags.Errors())
		}
	})
}

// briefForbiddenScaleAPI answers the reads after the scale with answers, then `active`.
type briefForbiddenScaleAPI struct {
	t            *testing.T
	answers      []string
	posts, reads int
}

func (a *briefForbiddenScaleAPI) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	switch {
	case req.Method == http.MethodPost:
		a.posts++
		writeTestJSON(a.t, w, http.StatusOK, map[string]any{"id": "c1", "uid": identityHeld, "state": "updating"})
	case strings.HasSuffix(req.URL.Path, "/networking/vpcs"):
		writeTestJSON(a.t, w, http.StatusOK, map[string]any{"items": []any{}, "totalCount": 0})
	case strings.Contains(req.URL.Path, "/runtime/events"):
		writeTestJSON(a.t, w, http.StatusOK, map[string]any{"events": []any{}})
	default:
		a.serveCluster(w)
	}
}

func (a *briefForbiddenScaleAPI) serveCluster(w http.ResponseWriter) {
	state := "active"
	if a.posts > 0 {
		a.reads++
		if a.reads <= len(a.answers) {
			state = a.answers[a.reads-1]
		}
	}
	if state == "forbidden" {
		writeTestJSON(a.t, w, http.StatusForbidden, map[string]any{"message": "Forbidden"})
		return
	}
	writeTestJSON(a.t, w, http.StatusOK, map[string]any{"id": "c1", "uid": identityHeld, "state": state,
		"clusterType": "/v1/regions/test/compute/cluster-types/test"})
}

// TestAPlanWarnsAboutAScaleItLeavesRunning checks the warning when the
// configured size returns to the settled count in state. The plan shows no
// resize even though scaling continues.
func TestAPlanWarnsAboutAScaleItLeavesRunning(t *testing.T) {
	for _, tc := range []struct {
		name       string
		state      string
		target     any
		configured int
		warns      bool
	}{
		{name: "set back to the settled count", state: "updating", target: 3, configured: 2, warns: true},
		{name: "set to the target", state: "updating", target: 3, configured: 3},
		{name: "updating without a scale", state: "updating", configured: 2},
		{name: "target already held", state: "updating", target: 2, configured: 2},
		{name: "settled", state: "active", target: 3, configured: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, api, req := versionDriftFixture(t, verRef(2))
			api.bound, api.state = 2, tc.state
			api.decorateRead = func(_ int, body map[string]any) {
				pool := map[string]any{"id": "workers", "nodeCount": 2}
				if tc.target != nil {
					pool["targetNodeCount"] = tc.target
				}
				body["state"], body["nodePools"] = tc.state, []any{pool}
			}
			refreshed := resource.ReadResponse{State: req.State, Private: req.Private}
			r.Read(t.Context(), req, &refreshed)
			raw, schema := testValue(t, r, clusterValues(verRef(2), verRef(2), tc.configured, tc.state))
			configured := tfsdk.State{Raw: raw, Schema: schema.Schema}
			var pools types.Map
			plan := tfsdk.Plan(refreshed.State)
			diags := configured.GetAttribute(t.Context(), path.Root(nameNodePool), &pools)
			if tc.configured != 2 {
				diags.Append(plan.SetAttribute(t.Context(), path.Root(nameNodePool), pools)...)
			}
			if diags.Append(refreshed.Diagnostics...); diags.HasError() {
				t.Fatal(diags)
			}
			resp := resource.ModifyPlanResponse{Plan: plan, Private: refreshed.Private}
			r.ModifyPlan(t.Context(), resource.ModifyPlanRequest{
				Config: tfsdk.Config(plan), Plan: plan, State: refreshed.State, Private: refreshed.Private,
			}, &resp)
			if resp.Diagnostics.HasError() || len(api.calls) != 0 {
				t.Fatalf("plan: %v, writes %v", resp.Diagnostics, api.calls)
			}
			const summary = `Pool "workers" is still being scaled`
			if got := hasWarning(resp.Diagnostics, summary); got != tc.warns {
				t.Fatalf("warns = %t, want %t: %v", got, tc.warns, resp.Diagnostics)
			}
			if tc.warns {
				containsAll(t, "the warning", diagText(resp.Diagnostics), "from 2 to 3 nodes",
					"Unless this plan replaces the cluster", ResourceName(clusterCancelOperationActionSuffix)+"` action, which needs Terraform 1.14 or later")
				if !resp.Plan.Raw.Equal(refreshed.State.Raw) {
					t.Error("the warning changed the plan")
				}
			}
		})
	}
}

// updatingClusterPlan starts with an updating cluster and an unchanged node
// count. It merges the values in change into the proposed plan.
func updatingClusterPlan(t *testing.T, wire http.RoundTripper, change map[string]tftypes.Value) resource.ModifyPlanResponse {
	t.Helper()
	client, err := k0rdent.New("https://api.example.test", k0rdent.WithTransport(wire))
	if err != nil {
		t.Fatal(err)
	}
	r := withMeta(&clusterResource{}, &Meta{Client: client, Region: "test", Project: "test", Wait: waitConfig{Timeout: time.Second, Interval: time.Microsecond}})
	values := clusterValues(verRef(2), verRef(2), 2, "updating")
	raw, schema := testValue(t, r, values)
	for name, value := range change {
		values[name] = value
	}
	planned, _ := testValue(t, r, values)
	plan := tfsdk.Plan{Raw: planned, Schema: schema.Schema}
	req := resource.ModifyPlanRequest{Config: tfsdk.Config(plan), Plan: plan, State: tfsdk.State{Raw: raw, Schema: schema.Schema}}
	setHeldUID(t, &req.Private, identityHeld)
	if ds := recordSSHAccess(t.Context(), req.Private); ds.HasError() {
		t.Fatal(ds)
	}
	resp := resource.ModifyPlanResponse{Plan: plan, Private: req.Private}
	r.ModifyPlan(t.Context(), req, &resp)
	return resp
}

// The read behind the scale warning can't hold up a plan that needs nothing
// else from the platform.
func TestTheScaleWarningReadsOnceAndBriefly(t *testing.T) {
	for _, status := range []int{http.StatusServiceUnavailable, http.StatusTooManyRequests} {
		reads := 0
		wire := newRateLimitTransport(retryTransportFunc(func(req *http.Request) (*http.Response, error) {
			reads++
			if deadline, ok := req.Context().Deadline(); !ok || time.Until(deadline) > 10*time.Second {
				t.Errorf("read %d has no short limit", reads)
			}
			w := httptest.NewRecorder()
			writeTestError(t, w, status, "not now")
			return w.Result(), nil
		}))
		wire.sleep = func(context.Context, time.Duration) error { return nil }
		resp := updatingClusterPlan(t, wire, nil)
		if len(resp.Diagnostics) != 0 || reads != 1 {
			t.Errorf("%d: %d reads, want 1, and diagnostics %v, want none", status, reads, resp.Diagnostics)
		}
	}
}

// A replacement ends the scale with the cluster.
func TestAReplacementDoesNotWarnAboutARunningScale(t *testing.T) {
	wire := retryTransportFunc(func(req *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		if strings.HasSuffix(req.URL.Path, "/clusters/c1") {
			writeTestJSON(t, w, http.StatusOK, map[string]any{"id": "c1", "uid": identityHeld, "state": "updating", "clusterType": verRef(2),
				"nodePools": []any{map[string]any{"id": "workers", "nodeCount": 2, "targetNodeCount": 3}}})
		} else {
			writeTestError(t, w, http.StatusNotFound, "not found")
		}
		return w.Result(), nil
	})
	const summary = `Pool "workers" is still being scaled`
	if resp := updatingClusterPlan(t, wire, nil); !hasWarning(resp.Diagnostics, summary) {
		t.Fatalf("an unchanged plan doesn't warn: %v", resp.Diagnostics)
	}
	replace := map[string]tftypes.Value{nameSSHAccess: opsWith(tftypes.NewValue(tftypes.String, nil), "ssh-ed25519 AAAA ops"), allowReplaceAttribute: tftypes.NewValue(tftypes.Bool, true)}
	if resp := updatingClusterPlan(t, wire, replace); hasWarning(resp.Diagnostics, summary) {
		t.Errorf("a replacement warns: %v", resp.Diagnostics)
	}
}
