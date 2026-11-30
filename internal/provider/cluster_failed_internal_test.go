package provider

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// The plan's warning on a cluster read `failed` ends with the advice to set
// `on_failed = "keep"` only where the plan waits for the cluster. A cluster
// already kept plans nothing, and so does one a cancel left `failed`, kept or
// not, so the advice would ask for what's already the case.
func TestAFailedClusterWarningAdvisesKeepOnlyWhereThePlanWaits(t *testing.T) {
	const advice = "To keep the cluster as it is, and plan no change for it, set `on_failed = \"keep\"`."
	for _, tc := range []struct {
		name   string
		reason string
		kept   bool
		advise bool
	}{
		{"waited on", "RESERVATION_FAILED", false, true},
		{"waited on, no reason recorded", "", false, true},
		{"kept", "RESERVATION_FAILED", true, false},
		{"after a cancel", string(k0rdent.StateReasonCANCELLED), false, false},
		{"after a cancel, kept", string(k0rdent.StateReasonCANCELLED), true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var diags diag.Diagnostics
			warnFailed(&diags, "c1", failedRead{Reason: tc.reason}, tc.kept, false, time.Minute, false)
			warnings := diags.Warnings()
			if len(warnings) != 1 || diags.HasError() {
				t.Fatalf("want one warning and no error, got %v", diags)
			}
			detail := warnings[0].Detail()
			if got := strings.Contains(detail, advice); got != tc.advise {
				t.Errorf("advises keep = %t, want %t:\n%s", got, tc.advise, detail)
			}
			if tc.advise && !strings.HasSuffix(detail, advice) {
				t.Errorf("the advice isn't the warning's last sentence:\n%s", detail)
			}
		})
	}
}

// A configuration that keeps creates, such as an unattended pipeline, is
// never told to run `-replace` or set `allow_replace` on a failed cluster.
func TestAFailedKeptCreateIsNeverAdvisedToReplace(t *testing.T) {
	t.Parallel()
	var diags diag.Diagnostics
	warnFailed(&diags, "c1", failedRead{Reason: "RESERVATION_FAILED"}, false, false, time.Minute, true)
	if text := diagText(diags); strings.Contains(text, "-replace") || strings.Contains(text, "allow_replace") ||
		strings.Contains(text, "then `terraform apply`") || !strings.Contains(text, "plans no replacement without proof") {
		t.Errorf("the plan warning for a kept create says:\n%s", text)
	}
}

// A wait stops on the first read of a cluster a cancel left `failed`, since
// the plan treats that cancel as final. Any other `failed` is still held for
// the provisional window.
func TestASettleWaitStopsOnACancelledCluster(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		reason k0rdent.StateReason
		stops  bool
	}{
		{k0rdent.StateReasonCANCELLED, true},
		{k0rdent.StateReasonRESERVATIONFAILED, false},
	} {
		failed := k0rdent.ClusterStateFailed
		body := k0rdent.Cluster{State: &failed, StateReason: &tc.reason}
		cfg := waitConfig{Timeout: 2 * time.Second, Interval: 10 * time.Millisecond, ProvisionalFailureWindow: time.Hour}
		var reads atomic.Int32
		err := clusterStates.awaitSettled(context.Background(), cfg, "the cluster to finish creating",
			func(context.Context) (*k0rdent.Cluster, *http.Response, []byte, error) {
				reads.Add(1)
				return &body, &http.Response{StatusCode: http.StatusOK, Header: http.Header{}}, nil, nil
			})
		if err == nil {
			t.Fatalf("%s: the wait passed", tc.reason)
		}
		if got := reads.Load() == 1; got != tc.stops {
			t.Errorf("%s: stopped on the first read = %t (%d reads), want %t: %v", tc.reason, got, reads.Load(), tc.stops, err)
		}
	}
}

// Only a fresh read of the kept create's own failed operation drops the
// replace advice from the plan's warning.
func TestPendingCreateFailedNeedsItsOwnFailedOperation(t *testing.T) {
	t.Parallel()
	const held, other = "00000000-0000-4000-8000-000000000009", "00000000-0000-4000-8000-000000000123"
	ctx := context.Background()
	for _, tc := range []struct {
		name, pending, uid, execution, status, reason string
		want                                          bool
	}{
		{"own failure", held, held, "create-1", "failed", "RESERVATION_FAILED", true},
		{"another UID", held, other, "create-1", "failed", "RESERVATION_FAILED", false},
		{"pending for another UID", other, other, "create-1", "failed", "RESERVATION_FAILED", false},
		{"another execution", held, held, "update-2", "failed", "RESERVATION_FAILED", false},
		{"still running", held, held, "create-1", "running", "", false},
		{"cancelled", held, held, "create-1", "failed", "CANCELLED", false},
		{"no completion time", held, held, "create-1", "failed", "RESERVATION_FAILED", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			operation := map[string]any{"executionId": tc.execution, "status": tc.status, "completedAt": "2026-09-22T00:20:00Z"}
			if tc.name == "no completion time" {
				delete(operation, "completedAt")
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				writeJSON(w, map[string]any{
					"id": "c1", "uid": tc.uid, "state": "failed", "stateReason": tc.reason, "clusterType": "/v1/regions/test/compute/cluster-types/test",
					"nodePools": []any{}, "nodeCount": 0, "selfLink": "/v1/regions/test/projects/test/compute/clusters/c1",
					"createdAt": "2026-09-22T00:00:00Z", "updatedAt": "2026-09-22T00:00:00Z", "tags": map[string]string{},
					"operation": operation,
				})
			}))
			t.Cleanup(server.Close)
			r := &clusterResource{meta: testClusterMeta(t, server.URL, time.Second)}
			raw, s := testValue(t, r, existingCluster(map[string]tftypes.Value{"uid": str(held), "state": str("failed")}))
			req := resource.ModifyPlanRequest{State: tfsdk.State{Raw: raw, Schema: s.Schema}}
			freshPrivate(t, &req.Private, nil)
			if d := recordUID(ctx, req.Private, held); d.HasError() {
				t.Fatal(d)
			}
			if d := recordPendingCreate(ctx, req.Private, pendingCreate{UID: tc.pending, Execution: "create-1"}); d.HasError() {
				t.Fatal(d)
			}
			if got := r.pendingCreateFailed(ctx, req); got != tc.want {
				t.Errorf("pendingCreateFailed = %t, want %t", got, tc.want)
			}
		})
	}
}

// A kept create, or one under a create token, recovers by plan, apply and the
// adopt-then-destroy flow, so none of its advice names `untaint` or `-replace`.
func TestUnattendedRecoveryAdvisesNoManualCommand(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	marked := memPrivate{}
	if d := recordTokenCreate(ctx, marked); d.HasError() {
		t.Fatal(d)
	}
	if !recoversUnattended(ctx, marked, types.StringNull()) || !recoversUnattended(ctx, memPrivate{}, types.StringValue(createTimeoutKeeps)) ||
		recoversUnattended(ctx, memPrivate{}, types.StringNull()) {
		t.Error("recoversUnattended doesn't follow keep and the token mark")
	}
	var unconfirmed, replacing diag.Diagnostics
	convergingCreate{kind: "cluster", keeps: true, key: createKey{id: "c1", generated: true}}.addUnconfirmed(&unconfirmed, errors.New("lost"), nil)
	existing{kind: "cluster", resourceName: ResourceName(clusterResourceSuffix), id: "c1", state: "creating", tagged: true,
		keeps: true}.warnReplacing(&replacing)
	for name, text := range map[string]string{
		"the destroy's busy advice": awaitTimedOutAdvice("creating", true),
		"an unconfirmed create":     diagText(unconfirmed),
		"the replace warning":       diagText(replacing),
		"a failed cluster's advice": failedAdvice(true),
	} {
		if strings.Contains(text, "terraform untaint") || strings.Contains(text, "-replace") {
			t.Errorf("%s names a manual command:\n%s", name, text)
		}
	}
}

// A create under a create token whose wait times out is replaced by the next
// apply, so it isn't told to untaint, and its row carries the token mark a
// destroy reads.
func TestATokenCreateThatTimesOutAdvisesNoUntaint(t *testing.T) {
	t.Parallel()
	platform := hardwarePlatform(t, "cluster")
	run := hardwareRun(t, "cluster", platform, map[string]tftypes.Value{
		createTokenAttribute: tftypes.NewValue(tftypes.String, "durable-token"),
	}, map[string]string{"create": "1s"})
	null := tftypes.NewValue(run.obj, nil)
	got := run.apply(context.Background(), null, run.plan(null, nil))
	text := strings.Join(diagnosticErrors(got.diags), "\n")
	var marks map[string][]byte
	if err := json.Unmarshal(got.private, &marks); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, "The cluster is still being created") || strings.Contains(text, "terraform untaint") ||
		string(marks[tokenCreateKey]) != "true" {
		t.Errorf("token mark %q, errors:\n%s", marks[tokenCreateKey], text)
	}
}
