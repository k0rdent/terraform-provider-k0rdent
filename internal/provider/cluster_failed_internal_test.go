package provider

import (
	"context"
	"fmt"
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
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

// The plan's warning on a cluster read `failed` ends with the advice to set
// `on_failed = "keep"` only where the plan waits for the cluster. A cluster
// already kept plans nothing, and so does one a cancel left `failed`, kept or
// not, so the advice would ask for what's already the case.
func TestAFailedClusterWarningAdvisesKeepOnlyWhereThePlanWaits(t *testing.T) {
	const advice = "To skip recovery, set `on_failed = \"keep\"`."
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
			f := createVerdictFixture{id: "c1", state: failedState, failure: failedRead{Reason: tc.reason}, window: time.Minute}
			if tc.kept {
				f.onFailed = types.StringValue(failedKept)
			}
			diags := plannedCreateReport(&f).diagnostics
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
	diags := plannedCreateReport(&createVerdictFixture{id: "c1", state: failedState, onCreateTimeout: types.StringValue(createTimeoutKeeps),
		failure: failedRead{Reason: "RESERVATION_FAILED"}, window: time.Minute}).diagnostics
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

// A kept create, or one under a create token, recovers by plan, apply and the
// adopt-then-destroy flow, so none of its advice names `untaint` or `-replace`.
func TestUnattendedRecoveryAdvisesNoManualCommand(t *testing.T) {
	t.Parallel()
	if !(createRecord{TokenSent: true}).recoversUnattended(types.StringNull()) || !(createRecord{}).recoversUnattended(types.StringValue(createTimeoutKeeps)) ||
		(createRecord{}).recoversUnattended(types.StringNull()) {
		t.Error("recoversUnattended doesn't follow keep and the token mark")
	}
	var replacing, refused diag.Diagnostics
	existing{kind: "cluster", resourceName: ResourceName(clusterResourceSuffix), id: "c1", state: "active", tagged: true,
		keeps: true}.warnUnownedReplacement(&refused)
	existing{kind: "cluster", resourceName: ResourceName(clusterResourceSuffix), id: "c1", state: "creating", tagged: true,
		keeps: true}.warnReplacing(&replacing)
	for name, text := range map[string]string{
		"the destroy's busy advice": awaitTimedOutAdvice("creating", true),
		"the replace warning":       diagText(replacing),
		"a failed cluster's advice": failedAdvice(true),
		"the ownership refusal":     diagText(refused),
	} {
		if strings.Contains(text, "terraform untaint") || strings.Contains(text, "-replace") ||
			name == "the ownership refusal" && strings.Contains(text, "terraform import") {
			t.Errorf("%s names a manual command:\n%s", name, text)
		}
	}
}

func TestEmptyStateRefusalDoesNotOfferReplacement(t *testing.T) {
	for _, tc := range []struct {
		name  string
		keeps bool
	}{
		{name: "ordinary create"},
		{name: "kept create", keeps: true},
	} {
		t.Run(tc.name, func(t *testing.T) { checkEmptyStateRefusalText(t, tc.keeps) })
	}
	t.Run("null prior state stays a create and cannot adopt", checkNullStateCannotAdoptWithReplaceOptIn)
}

func checkEmptyStateRefusalText(t *testing.T, keeps bool) {
	t.Helper()
	var diags diag.Diagnostics
	existing{kind: "cluster", resourceName: ResourceName(clusterResourceSuffix), id: "c1", state: "active",
		tagged: true, keeps: keeps, live: createLookup{found: true, uid: heldDeleteUID}}.warnUnownedReplacement(&diags)
	text := diagText(diags)
	containsAll(t, "the existing-object warning", text, "If this state doesn't hold it", "deletes nothing")
	if !strings.Contains(strings.ToLower(text), "choose another `id`") {
		t.Errorf("the refusal doesn't offer another id:\n%s", text)
	}
	containsAll(t, "the unmanaged-object advice", text, adoptLine(heldDeleteUID))
	for _, wrong := range []string{
		"Choose another `id`, or set `allow_replace = true`",
		"Otherwise choose another `id`. To replace it on purpose",
	} {
		if strings.Contains(text, wrong) {
			t.Errorf("the refusal offers replacement without held state: %q\n%s", wrong, text)
		}
	}
}

func checkNullStateCannotAdoptWithReplaceOptIn(t *testing.T) {
	platform := hardwarePlatform(t, "cluster")
	platform.set("active")
	platform.conflictOnCreate = true
	run := hardwareRun(t, "cluster", platform,
		map[string]tftypes.Value{allowReplaceAttribute: tftypes.NewValue(tftypes.Bool, true)}, nil)
	null := tftypes.NewValue(run.obj, nil)
	planned := run.plan(null, nil)
	if len(planned.replace) != 0 {
		t.Errorf("null prior state requires replacement of %v", planned.replace)
	}
	got := run.apply(context.Background(), null, planned)
	if len(diagnosticErrors(got.diags)) == 0 || !got.state.IsNull() {
		t.Errorf("apply state null = %t, diagnostics = %v, want a refused create with empty state",
			got.state.IsNull(), diagnosticErrors(got.diags))
	}
	if text := strings.Join(diagnosticErrors(got.diags), "\n"); !strings.Contains(text, adoptUIDAttribute) {
		t.Errorf("the refusal doesn't say how to take the cluster over:\n%s", text)
	}
	if n := platform.sent(http.MethodPost, ""); n != 0 {
		t.Errorf("creates sent = %d, want none and no adoption", n)
	}
}

// A token alone does not prevent timeout taint. Keep the current row by untainting first.
func TestATokenCreateThatTimesOutWarnsBeforeReplacement(t *testing.T) {
	t.Parallel()
	platform := hardwarePlatform(t, "cluster")
	run := hardwareRun(t, "cluster", platform, map[string]tftypes.Value{
		createTokenAttribute: tftypes.NewValue(tftypes.String, "durable-token"),
	}, map[string]string{"create": "1s", "update": "1s"})
	null := tftypes.NewValue(run.obj, nil)
	got := run.apply(context.Background(), null, run.plan(null, nil))
	text := strings.Join(diagnosticErrors(got.diags), "\n")
	record := protocolCreateRecord(t, got.private)
	if !strings.Contains(text, "The cluster is still being created") || !strings.Contains(text, "terraform untaint") || !strings.Contains(text, "create-before-destroy") || !record.TokenSent {
		t.Errorf("create record %+v, errors:\n%s", record, text)
	}
}

// Each place that gives advice for a cluster created under a create token
// reads the token mark: the refresh that finds another UID, the plan warning
// on a failed cluster, and the resume that waits on it.
func TestATokenCreatedClusterGetsNoManualAdviceAtEachStep(t *testing.T) {
	t.Parallel()
	const other = "00000000-0000-4000-8000-000000000123"
	platform := hardwarePlatform(t, "cluster")
	platform.createState = "active"
	run := hardwareRun(t, "cluster", platform, map[string]tftypes.Value{
		createTokenAttribute: tftypes.NewValue(tftypes.String, "durable-token"),
	}, map[string]string{"create": "5s", "update": "5s"})
	null := tftypes.NewValue(run.obj, nil)
	created := run.apply(context.Background(), null, run.plan(null, nil))
	if errs := diagnosticErrors(created.diags); len(errs) != 0 {
		t.Fatalf("create: %v", errs)
	}
	manual := func(text string) bool {
		return strings.Contains(text, "import it") || strings.Contains(text, "-replace") || strings.Contains(text, "terraform untaint")
	}

	held := platform.body["uid"]
	platform.body["uid"] = other
	read, err := run.ps.ReadResource(context.Background(), &tfprotov6.ReadResourceRequest{
		TypeName: run.typeName, CurrentState: run.dynamic(created.state), Private: created.private,
	})
	if err != nil {
		t.Fatal(err)
	}
	var refresh string
	for _, d := range read.Diagnostics {
		refresh += d.Summary + ": " + d.Detail + "\n"
	}
	if !strings.Contains(refresh, "another cluster now") || manual(refresh) {
		t.Errorf("the refresh that found another UID says:\n%s", refresh)
	}
	platform.body["uid"] = held

	platform.set("failed")
	platform.body["stateReason"] = "RESERVATION_FAILED"
	platform.body["operation"] = map[string]any{"executionId": "later", "status": "failed", "completedAt": "2026-01-01T00:00:00Z"}
	refreshed, private := run.read(created.state, created.private)
	planned := run.plan(refreshed, private)
	warnings := strings.Join(planned.warnings, "\n")
	if !strings.Contains(warnings, "is failed") || manual(warnings) {
		t.Errorf("the plan warning on the failed cluster says:\n%s", warnings)
	}
	resumed := run.apply(context.Background(), refreshed, planned)
	errs := strings.Join(diagnosticErrors(resumed.diags), "\n")
	if !strings.Contains(errs, "still failed") || manual(errs) {
		t.Errorf("the resume on the failed cluster says:\n%s", errs)
	}
}

// A derived token recovers a replacement only when that object carries the
// token this state recorded. Otherwise the plan names the UID to take it over by.
func TestADerivedTokenCreatedClusterReplacedWithoutTokenAdvisesAdoptUID(t *testing.T) {
	t.Parallel()
	platform := hardwarePlatform(t, "cluster")
	platform.createState = "active"
	run := hardwareRun(t, "cluster", platform, nil, map[string]string{"create": "5s", "update": "5s"})
	null := tftypes.NewValue(run.obj, nil)
	created := run.apply(context.Background(), null, run.plan(null, nil))
	if errs := diagnosticErrors(created.diags); len(errs) != 0 {
		t.Fatalf("create: %v", errs)
	}
	if record := protocolCreateRecord(t, created.private); record.TokenSent || record.TagDigest == "" {
		t.Fatalf("derived create record = %+v, want no durable token mark and its digest", record)
	}

	platform.body["uid"] = identityOther
	platform.body["tags"] = map[string]any{}
	refreshed, _ := run.read(created.state, created.private)
	if !refreshed.IsNull() {
		t.Fatalf("the refresh kept the row over an untagged replacement: %v", refreshed)
	}
	planned := strings.Join(run.plan(null, nil).warnings, "\n")
	if !strings.Contains(planned, adoptLine(identityOther)) {
		t.Errorf("the plan after an untagged replacement says:\n%s", planned)
	}
}

// A destroy has no configuration, so its busy-wait timeout reads the token
// mark to leave out the untaint advice. The platform answers in process and the
// timeout runs on the bubble's clock, so it can only end the busy wait, never
// the delete or the read before it.
func TestATokenCreatedClusterDestroyTimeoutAdvisesNoUntaint(t *testing.T) {
	t.Parallel()
	synctest.Test(t, checkDestroyTimeoutAdvice)
}

func checkDestroyTimeoutAdvice(t *testing.T) {
	client := testHandlerClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			writeTestError(t, w, http.StatusConflict, "fixture: the cluster is creating")
			return
		}
		writeTestJSON(t, w, http.StatusOK, map[string]any{"id": "c1", "uid": identityHeld, "state": "creating"})
	}))
	for _, marked := range []bool{false, true} {
		r := withMeta(&clusterResource{}, &Meta{Client: client, Region: "test", Project: "test",
			Wait: waitConfig{Timeout: 300 * time.Millisecond, Interval: 10 * time.Millisecond}})
		raw, s := testValue(t, r, existingCluster(map[string]tftypes.Value{"uid": str(identityHeld), "state": str("creating"),
			onDestroyBusyAttribute: str(destroyWaits)}))
		req := resource.DeleteRequest{State: tfsdk.State{Raw: raw, Schema: s.Schema}}
		freshPrivate(t, &req.Private, nil)
		if d := recordUID(context.Background(), req.Private, identityHeld); d.HasError() {
			t.Fatal(d)
		}
		if marked {
			if d := (createRecord{UID: identityHeld, TokenSent: true}).save(context.Background(), req.Private); d.HasError() {
				t.Fatal(d)
			}
		}
		resp := resource.DeleteResponse{State: req.State}
		r.Delete(context.Background(), req, &resp)
		text := diagText(resp.Diagnostics)
		if !strings.Contains(text, "did not finish before the destroy timed out") || strings.Contains(text, "terraform untaint") == marked {
			t.Errorf("token mark %t, the destroy says:\n%s", marked, text)
		}
	}
}

// TestAKeptFailureIsNeverWaitedOn checks that the error doesn't suggest
// waiting for recovery with `on_failed = "keep"`. A failure after planning
// calls for a new plan.
func TestAKeptFailureIsNeverWaitedOn(t *testing.T) {
	pools := types.MapNull(clusterNodePoolObjectType())
	const waits = "Plan and apply the same configuration to wait again"
	live := *decodeAs[cluster.Observation](t, map[string]any{"id": "c1", "state": failedState})
	for policy, kept := range map[string]bool{failedKept: true, failedWaits: false} {
		u := &clusterUpdate{record: createRecord{UID: "u", Execution: "create"}, state: clusterModel{NodePool: pools}, plan: clusterModel{NodePool: pools, SecurityGroups: types.ListUnknown(types.StringType),
			OnFailed: types.StringValue(policy), OnCreateTimeout: types.StringValue(createTimeoutKeeps)}}
		text := u.failedWriteRefusal(t.Context(), live).Error()
		if strings.Contains(text, waits) == kept || strings.Contains(text, "It changed since the plan, so plan again.") != kept {
			t.Errorf("on_failed = %q: %s", policy, text)
		}
	}
}

func TestFailedClusterTakeoverReportsARefusedFinalRead(t *testing.T) {
	for status, next := range map[int]string{
		http.StatusForbidden:           "Check that this credential can read the cluster",
		http.StatusNotFound:            "the next apply creates it",
		http.StatusInternalServerError: "Apply again later",
	} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var last atomic.Int32
			wire := retryTransportFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method != http.MethodGet || req.URL.Query().Get("includeStages") != "true" {
					t.Errorf("unexpected request: %s %s", req.Method, req.URL)
				}
				last.Add(1)
				reply := httptest.NewRecorder()
				writeTestError(t, reply, status, "read refused")
				return reply.Result(), nil
			})
			meta := resendMetaWithTransport(t, "https://example.test", wire)
			h := heldCluster{client: meta.Client, target: clusterTarget{region: "test", project: "test"}, id: "c1"}
			create := clusterCreate{r: withMeta(&clusterResource{}, meta), observed: &clusterCreateObservation{uid: identityHeld}}
			got := create.finishFailedTakeover(t.Context(), h, createVerdict{failure: "the cluster failed"}, failedClusterWait{})
			if !got.clear || !got.diagnostics.HasError() || last.Load() != 1 {
				t.Fatalf("want one read and an error with no state, got %d reads and %+v", last.Load(), got)
			}
			detail := diagText(got.diagnostics)
			if strings.Contains(detail, "doesn't show whether") {
				t.Errorf("the diagnostic assumes the read succeeded: %s", detail)
			}
			containsAll(t, "the takeover", detail, "Could not read the failed cluster", fmt.Sprint(status), "read refused", "No state was recorded",
				"reported it as failed: the cluster failed", next)
			if status == http.StatusNotFound && strings.Contains(detail, "on_failed") {
				t.Errorf("the diagnostic offers to keep a cluster that's gone: %s", detail)
			}
		})
	}
}

func TestFailedClusterPlanDoesNotPromiseToWaitForAResize(t *testing.T) {
	wire := retryTransportFunc(func(_ *http.Request) (*http.Response, error) {
		reply := httptest.NewRecorder()
		writeTestError(t, reply, http.StatusNotFound, "not found")
		return reply.Result(), nil
	})
	meta := resendMetaWithTransport(t, "https://example.test", wire)
	r := withMeta(&clusterResource{}, meta)
	prior := clusterValues(verRef(2), verRef(2), 2, failedState)
	raw, schema := testValue(t, r, prior)
	prior[nameNodePool] = workersValue(3)
	proposed, _ := testValue(t, r, prior)
	plan := tfsdk.Plan{Raw: proposed, Schema: schema.Schema}
	req := resource.ModifyPlanRequest{Config: tfsdk.Config(plan), Plan: plan, State: tfsdk.State{Raw: raw, Schema: schema.Schema}}
	resp := resource.ModifyPlanResponse{Plan: plan}
	r.planClusterRecovery(t.Context(), req, &resp, identityHeld, createRecord{TokenSent: true})
	detail := diagText(resp.Diagnostics)
	if resp.Diagnostics.HasError() || strings.Contains(detail, "waits up to") || strings.Contains(detail, "wait again") ||
		!strings.Contains(detail, "once the cluster is active") {
		t.Fatalf("unexpected resize warning: %s", detail)
	}
}
