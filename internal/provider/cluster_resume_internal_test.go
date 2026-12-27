package provider

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

const pendingExecution = "create-1"

var pendingCompleted = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// failedUnderItsCreate answers every read of the held cluster `failed` by the
// pending create's own execution, completed long before the failure window.
func failedUnderItsCreate(body map[string]any) {
	body["state"] = failedState
	body["nodePools"] = []any{map[string]any{"id": "workers", "nodeCount": 1}}
	body["operation"] = map[string]any{"executionId": pendingExecution, "status": "failed",
		"completedAt": pendingCompleted.Format(time.RFC3339)}
}

// updatePending is identityAPI.update for a cluster last read `failed` while
// its own create, by pendingExecution, was pending, and a plan that waits on it
// with changes applied. It answers the create record the update leaves in
// private state.
func updatePending(t *testing.T, p *identityAPI, changes map[string]tftypes.Value) (resource.UpdateResponse, createRecord) {
	t.Helper()
	state := map[string]tftypes.Value{"uid": str(identityHeld), "state": str(failedState), "display_name": str("old"),
		"node_pool": workersValue(1)}
	plan := with(with(state, map[string]tftypes.Value{"state": tftypes.NewValue(tftypes.String, tftypes.UnknownValue)}), changes)
	server := p.server(t)
	r := withMeta(&clusterResource{}, testClusterMeta(t, server.URL, 5*time.Second))
	stateRaw, s := testValue(t, r, existingCluster(state))
	planRaw, _ := testValue(t, r, existingCluster(plan))
	req := resource.UpdateRequest{
		State: tfsdk.State{Raw: stateRaw, Schema: s.Schema},
		Plan:  tfsdk.Plan{Raw: planRaw, Schema: s.Schema},
	}
	freshPrivate(t, &req.Private, nil)
	ctx := context.Background()
	if d := recordUID(ctx, req.Private, identityHeld); d.HasError() {
		t.Fatal(d)
	}
	if d := (createRecord{UID: identityHeld, Execution: pendingExecution}).save(ctx, req.Private); d.HasError() {
		t.Fatal(d)
	}
	resp := resource.UpdateResponse{State: tfsdk.State{Raw: planRaw, Schema: s.Schema}, Private: req.Private}
	r.Update(ctx, req, &resp)
	return resp, loadCreateRecord(ctx, resp.Private, identityHeld)
}

// A resume that proved the cluster's own create failed doesn't wait out the
// failure window again when the rest of the plan sends nothing: neither a plan
// that respells `cluster_type`, which changes nothing the platform holds, nor
// one whose `node_pool` stops naming a pool. The failure is recorded once, as a
// warning, and the apply succeeds.
func TestAProvedFailureIsNotWaitedOutTwice(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		changes map[string]tftypes.Value
		reads   int
	}{
		"cluster_type respelled":        {map[string]tftypes.Value{"cluster_type": str("/v1/regions/test/compute/cluster-types/test/")}, 2},
		"node_pool stops naming a pool": {map[string]tftypes.Value{"node_pool": tftypes.NewValue(workersValue(1).Type(), nil)}, 3},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := &identityAPI{groups: []any{}, onGet: func(_ int, body map[string]any) int {
				failedUnderItsCreate(body)
				return http.StatusOK
			}}
			resp, record := updatePending(t, p, tc.changes)
			text := diagText(resp.Diagnostics)
			if resp.Diagnostics.HasError() || strings.Count(text, failedCreateSummary) != 1 || p.gets != tc.reads || len(p.writes()) != 0 {
				t.Fatalf("%d reads, want %d, writes %v, diagnostics:\n%s", p.gets, tc.reads, p.writes(), text)
			}
			if !record.failed() || !record.CompletedAt.Equal(pendingCompleted) {
				t.Errorf("create record %+v, want the failure recorded", record)
			}
			if got := recordedModel(t, resp); got.State.ValueString() != failedState {
				t.Errorf("recorded state %s, want failed", got.State)
			}
		})
	}
}

// A cluster whose own pending create was last read `failed` is resumed before
// a mixed update: the failure is proved and recorded before the PATCH goes.
func TestAPendingFailedClusterIsResumedBeforeAMixedUpdate(t *testing.T) {
	t.Parallel()
	patched := -1
	p := &identityAPI{groups: []any{}}
	p.onGet = func(n int, body map[string]any) int {
		failedUnderItsCreate(body)
		if patched < 0 && len(p.calls) > 0 {
			patched = n
		}
		return http.StatusOK
	}
	resp, record := updatePending(t, p, map[string]tftypes.Value{"display_name": str("new")})
	text := diagText(resp.Diagnostics)
	if calls := p.writes(); len(calls) != 1 || !strings.Contains(calls[0], `"displayName":"new"`) {
		t.Fatalf("writes %v, want the one metadata PATCH:\n%s", calls, text)
	}
	if strings.Count(text, failedCreateSummary) != 1 || patched != 5 {
		t.Errorf("the PATCH went after read %d, want after the preflight, the resume poll, its confirm and the write gate, diagnostics:\n%s", patched-1, text)
	}
	if !record.failed() || !record.CompletedAt.Equal(pendingCompleted) {
		t.Errorf("create record %+v, want the failure recorded", record)
	}
}
