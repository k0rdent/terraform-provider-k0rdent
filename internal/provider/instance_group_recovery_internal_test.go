package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func TestReReviewCompletedGrowthReceiptBlocksLaterGrowth(t *testing.T) {
	testGrowthRecoveryStage(t, 1, "lost read", "complete", 1, 3, true, false)
}

func TestReReviewLostGrowthAfterCorrectionStrandsReceipt(t *testing.T) {
	for _, outcome := range []string{"updating", "short zero"} {
		t.Run(outcome, func(t *testing.T) {
			testGrowthRecoveryStage(t, 3, "lost response", outcome, 1, 3, false, false)
		})
	}
}

func TestReReviewNoHostGrowthCannotBeCorrected(t *testing.T) {
	for _, start := range []int{1, 0} {
		t.Run(fmt.Sprint(start), func(t *testing.T) {
			testGrowthRecoveryStage(t, 1, "short response", "short zero", start, 3, false, false)
		})
	}
}

func TestInstanceGroupGrowthRecoveryStageMatrix(t *testing.T) {
	for _, stage := range []struct {
		name string
		call int
	}{{"requested", 1}, {"settled-short", 0}, {"correction requested", 2}, {"follow-on requested", 3}} {
		outcomes := []string{"updating", "complete", "short zero", "short one", "concurrent"}
		if stage.call == 1 {
			outcomes = append(outcomes, "short two")
		}
		interruptions := []string{"lost response", "lost read", "timeout"}
		if stage.call == 0 {
			interruptions = []string{"lost read", "timeout"}
		}
		testGrowthStageCases(t, stage.name, stage.call, interruptions, outcomes)
	}
}

func testGrowthStageCases(t *testing.T, stage string, call int, interruptions, outcomes []string) {
	for _, interruption := range interruptions {
		for _, outcome := range outcomes {
			for _, refresh := range []bool{false, true} {
				name := stage + "/" + interruption + "/" + outcome
				if refresh {
					name += "/refresh"
				}
				t.Run(name, func(t *testing.T) {
					testGrowthRecoveryStage(t, call, interruption, outcome, 1, 4, false, refresh)
				})
			}
		}
	}
}

func testGrowthRecoveryStage(t *testing.T, interruptedCall int, interruption, outcome string, start, goal int, laterGrowth, refresh bool) {
	t.Helper()
	f := &growthMatrixPlatform{
		interruptedCall: interruptedCall, interruption: interruption,
		desired: start, held: start, revision: 10,
	}
	wire := retryTransportFunc(func(req *http.Request) (*http.Response, error) {
		return f.roundTrip(t, req)
	})
	// The fake interrupts at a named request. A short wait budget would let
	// scheduler delay decide which stage the apply reaches before that request.
	run := groupRecoveryProtocol(t, wire, time.Hour)
	initial := run(start)
	prior, private := initial.read(initial.config, nil)
	grow := run(goal)
	if f.interruptedCall != 1 {
		first := grow.apply(t.Context(), prior, grow.plan(prior, private))
		if errs := diagnosticErrors(first.diags); len(errs) != 1 || !slices.Equal(f.requests, []int{goal}) {
			t.Fatalf("prepare a short settle: writes %v, errors %v", f.requests, errs)
		}
		if got := groupProtocolReceiptStage(t, first.private, "instance_group_growth"); got != "settled-short" {
			t.Fatalf("after short settle: stage %q", got)
		}
		prior, private = first.state, first.private
	}
	result, stage := f.interruptGrowth(t, grow, prior, private)
	prior, private = result.state, result.private
	prefix := []int{goal, 2, goal}[:max(1, interruptedCall)]
	if !slices.Equal(f.requests, prefix) {
		t.Fatalf("interrupted writes %v, want %v", f.requests, prefix)
	}
	refuse := f.resumeGrowthPlatform(start, goal, outcome)
	if refresh || laterGrowth {
		prior, private = grow.read(prior, private)
		assertGrowthRefreshStage(t, private, stage, interruptedCall, outcome, refuse)
	}
	target, want := f.growthRetryTarget(t, grow, prior, private, prefix, goal, outcome, refuse, laterGrowth)
	retry := run(target)
	result = retry.apply(t.Context(), prior, retry.plan(prior, private))
	f.assertGrowthRecovery(t, retry, result, target, want, refuse)
}

const growthMatrixGroupPath = "/v1/regions/test/projects/test/compute/instance-groups/pig"

type growthMatrixPlatform struct {
	interruptedCall int
	interruption    string

	desired, held, revision      int
	execution                    string
	requests                     []int
	denied, timedOut, concurrent bool
	remainingReads, settledHeld  int
	lastShort                    int
	stop                         context.CancelFunc
}

func (f *growthMatrixPlatform) snapshot() map[string]any {
	body := deletingGroupBody("active")
	body["updatedAt"] = fmt.Sprintf("2026-10-11T22:08:%02dZ", f.revision)
	if f.execution != "" {
		body["state"], body["executionId"] = "updating", f.execution
	} else if f.held < f.desired || f.lastShort == f.revision {
		body["stateReason"] = "TIMEOUT"
	}
	if f.concurrent {
		body["description"] = "changed independently"
	}
	body["nodePools"] = []any{map[string]any{
		"id": "30000000-0000-4000-8000-000000000000", "nodePool": "hosts", "desiredCount": f.desired,
		"readyCount": f.held, "notReadyCount": 0,
	}}
	return body
}

func (f *growthMatrixPlatform) settle() {
	f.execution, f.held = "", f.settledHeld
	if f.held < f.desired {
		f.lastShort = f.revision
	}
}

func (f *growthMatrixPlatform) roundTrip(t *testing.T, req *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	switch {
	case req.URL.Path == growthMatrixGroupPath+"/scale" && req.Method == http.MethodPost:
		return f.postGrowth(t, req, w)
	case req.URL.Path == growthMatrixGroupPath && req.Method == http.MethodGet:
		return f.readGroup(t, req, w)
	case req.URL.Path == "/v1/regions/test/projects/test/networking/vpcs":
		writeTestJSON(t, w, http.StatusOK, map[string]any{"items": []any{}})
	default:
		t.Fatalf("unexpected request: %s %s", req.Method, req.URL)
	}
	return w.Result(), nil
}

func (f *growthMatrixPlatform) admitGrowth(size int) {
	f.requests = append(f.requests, size)
	f.revision++
	if size == f.held {
		f.desired, f.lastShort = size, f.revision
	} else {
		f.desired, f.settledHeld = size, size
		f.execution, f.remainingReads = fmt.Sprintf("scale-%d", f.revision), 1
		if len(f.requests) == 1 && f.interruptedCall != 1 {
			f.settledHeld = 2
		}
		if len(f.requests) == f.interruptedCall && f.interruption == "short response" {
			f.settledHeld = f.held
		}
	}
}

func (f *growthMatrixPlatform) postGrowth(t *testing.T, req *http.Request, w *httptest.ResponseRecorder) (*http.Response, error) {
	var body struct{ NodePools []struct{ Size int } }
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil || len(body.NodePools) != 1 {
		t.Fatalf("bad scale payload: %v, %v", body, err)
	}
	size := body.NodePools[0].Size
	f.admitGrowth(size)
	if len(f.requests) == f.interruptedCall {
		switch f.interruption {
		case "lost response":
			writeTestError(t, w, http.StatusForbidden, "lost scale response")
			return w.Result(), nil
		case "lost read":
			f.denied = true
		case "timeout":
			f.timedOut = true
		}
	}
	writeTestJSON(t, w, http.StatusOK, f.growthAnswer(t))
	return w.Result(), nil
}

func (f *growthMatrixPlatform) growthAnswer(t *testing.T) map[string]any {
	t.Helper()
	bodySnap := f.snapshot()
	if f.execution != "" {
		// Accepted writes omit live counts. A later read has to prove them.
		omitGroupFixtureLiveCounts(t, bodySnap)
	}
	return bodySnap
}

func (f *growthMatrixPlatform) readGroup(t *testing.T, req *http.Request, w *httptest.ResponseRecorder) (*http.Response, error) {
	if f.denied {
		writeTestError(t, w, http.StatusForbidden, "lost group read")
		return w.Result(), nil
	}
	if f.timedOut {
		f.stop()
		<-req.Context().Done()
		return nil, req.Context().Err()
	}
	if f.execution != "" && !f.concurrent {
		if f.remainingReads == 0 {
			f.settle()
		} else {
			f.remainingReads--
		}
	}
	writeTestJSON(t, w, http.StatusOK, f.snapshot())
	return w.Result(), nil
}

func (f *growthMatrixPlatform) interruptGrowth(t *testing.T, grow *protocolRun, prior tftypes.Value, private []byte) (applied, string) {
	t.Helper()
	plan := grow.plan(prior, private)
	ctx, cancel := context.WithCancel(t.Context())
	f.stop = cancel
	if f.interruptedCall == 0 {
		// Interrupt recovery's first read, before it can request a correction.
		f.denied, f.timedOut = f.interruption == "lost read", f.interruption == "timeout"
	}
	result := grow.apply(ctx, prior, plan)
	cancel()
	f.stop = nil
	if errs := diagnosticErrors(result.diags); len(errs) == 0 {
		t.Fatal("the interruption should return an error")
	}
	stage := map[int]string{0: "settled-short", 1: "requested", 2: "correction-requested", 3: "follow-on-requested"}[f.interruptedCall]
	if f.interruptedCall == 2 && f.interruption != "lost response" {
		stage = "corrected"
	}
	if f.interruption == "short response" {
		stage = "settled-short"
	}
	if got := groupProtocolReceiptStage(t, result.private, "instance_group_growth"); got != stage {
		t.Fatalf("interruption recorded stage %q, want %q", got, stage)
	}
	return result, stage
}

func (f *growthMatrixPlatform) resumeGrowthPlatform(start, goal int, outcome string) bool {
	f.denied, f.timedOut = false, false
	refuse := outcome == "concurrent"
	switch f.interruptedCall {
	case 0:
		refuse = f.replaceSettledGrowth(start, goal, outcome)
	case 2:
		refuse = f.replaceGrowthCorrection(outcome, refuse)
	default:
		f.finishPendingGrowth(outcome)
	}
	f.concurrent = outcome == "concurrent"
	return refuse
}

func (f *growthMatrixPlatform) replaceSettledGrowth(start, goal int, outcome string) bool {
	// The exact active snapshot is already recorded. A newly updating
	// group, a different held count, or a later full count is unrelated.
	switch outcome {
	case "updating":
		f.execution, f.remainingReads = "different-operation", 1000
	case "complete":
		f.held = goal
	case "short zero":
		f.held = start
	}
	return outcome != "short one"
}

func (f *growthMatrixPlatform) replaceGrowthCorrection(outcome string, refuse bool) bool {
	// The correction contract is synchronous and changes only desired
	// counts. Results with a new workflow or different held counts cannot
	// verify that correction, even if their desired counts match.
	switch outcome {
	case "updating":
		f.execution, f.remainingReads, f.settledHeld = "different-operation", 1000, f.held
		refuse = true
	case "short zero":
		f.held, refuse = 0, true
	case "short one":
		f.held, refuse = 1, true
	}
	return refuse
}

func (f *growthMatrixPlatform) finishPendingGrowth(outcome string) {
	switch outcome {
	case "complete":
		f.settledHeld = f.desired
	case "short zero":
		f.settledHeld = f.held
	case "short one":
		f.settledHeld = f.held + 1
	case "short two":
		f.settledHeld = f.held + 2
	}
	if f.execution != "" {
		if outcome == "updating" {
			f.remainingReads = 4
		} else {
			f.settle()
		}
	}
}

func assertGrowthRefreshStage(t *testing.T, private []byte, stage string, interruptedCall int, outcome string, refuse bool) {
	t.Helper()
	got := groupProtocolReceiptStage(t, private, "instance_group_growth")
	wantStage := stage
	switch {
	case refuse:
	case interruptedCall == 2:
		wantStage = "corrected"
	case outcome == "complete":
		wantStage = ""
	case outcome != "updating":
		wantStage = "settled-short"
	}
	if got != wantStage {
		t.Fatalf("refresh stage = %q, want %q", got, wantStage)
	}
}

func (f *growthMatrixPlatform) growthRetryTarget(t *testing.T, grow *protocolRun, prior tftypes.Value, private []byte,
	prefix []int, goal int, outcome string, refuse, laterGrowth bool) (int, []int) {
	t.Helper()
	target := goal
	want := slices.Clone(prefix)
	switch {
	case refuse:
		// A different target guarantees Update runs even if refresh saw full counts.
		if f.held == f.desired && f.desired == goal {
			target++
		}
	case f.interruptedCall == 2:
		want = append(want, goal)
	case f.held < f.desired && outcome != "updating":
		want = append(want, f.held, goal)
	case laterGrowth:
		if plan := grow.plan(prior, private); !plan.state.Equal(prior) {
			t.Fatal("refresh at the recorded target should plan no change")
		}
		target, want = goal+1, append(want, goal+1)
	}
	return target, want
}

func (f *growthMatrixPlatform) assertGrowthRecovery(t *testing.T, retry *protocolRun, result applied, target int, want []int, refuse bool) {
	t.Helper()
	errs := diagnosticErrors(result.diags)
	if !slices.Equal(f.requests, want) {
		t.Fatalf("recovery writes %v, want %v, errors %v", f.requests, want, errs)
	}
	if refuse {
		if len(errs) == 0 || !hasGroupProtocolReceipt(t, result.private, "instance_group_growth") {
			t.Fatalf("unrelated change must fail with its receipt intact: %v", errs)
		}
		return
	}
	if len(errs) != 0 || f.desired != target || f.held != target ||
		!groupProtocolSize(t, result.state).Equal(tftypes.NewValue(tftypes.Number, target)) ||
		hasGroupProtocolReceipt(t, result.private, "instance_group_growth") {
		t.Fatalf("completion: desired %d held %d, private %s, errors %v", f.desired, f.held, result.private, errs)
	}
	state, _ := retry.read(result.state, result.private)
	conforms(t, result.state, state)
}

func groupRecoveryProtocol(t *testing.T, wire http.RoundTripper, timeout time.Duration) func(int, ...string) *protocolRun {
	run := groupRecoveryPoolsProtocol(t, wire, timeout)
	return func(size int, releases ...string) *protocolRun {
		return run(map[string]int{"hosts": size}, releases...)
	}
}

func groupRecoveryPoolsProtocol(t *testing.T, wire http.RoundTripper, timeout time.Duration) func(map[string]int, ...string) *protocolRun {
	t.Helper()
	const endpoint = "https://api.example.test"
	client, err := k0rdent.New(endpoint, k0rdent.WithTransport(wire))
	if err != nil {
		t.Fatal(err)
	}
	meta := &Meta{Client: client, Region: "test", Project: "test", Wait: waitConfig{Interval: time.Millisecond, Timeout: timeout}}
	p := inProcessGroupProvider{aiProvider: &aiProvider{}, meta: meta}
	pool := tftypes.Object{AttributeTypes: map[string]tftypes.Type{"size": tftypes.Number}}
	return func(sizes map[string]int, releases ...string) *protocolRun {
		cfg := opsGroup("active")
		delete(cfg, "ssh_access")
		cfg["uid"] = str(identityHeld)
		pools := make(map[string]tftypes.Value, len(sizes))
		for name, size := range sizes {
			pools[name] = tftypes.NewValue(pool, map[string]tftypes.Value{"size": tftypes.NewValue(tftypes.Number, size)})
		}
		cfg["node_pool"] = tftypes.NewValue(tftypes.Map{ElementType: pool}, pools)
		if len(releases) != 0 {
			set := tftypes.Set{ElementType: tftypes.String}
			values := make([]tftypes.Value, 0, len(releases))
			for _, id := range releases {
				values = append(values, str(id))
			}
			cfg["release_instances"] = tftypes.NewValue(tftypes.Map{ElementType: set},
				map[string]tftypes.Value{"hosts": tftypes.NewValue(set, values)})
		}
		return newProtocolRunWithProvider(t, endpoint, instanceGroupResourceSuffix, cfg, nil, p)
	}
}

func hasGroupProtocolReceipt(t *testing.T, private []byte, name string) bool {
	t.Helper()
	return groupProtocolReceiptStage(t, private, name) != ""
}

func groupProtocolReceiptStage(t *testing.T, private []byte, name string) string {
	t.Helper()
	var keys map[string][]byte
	if len(private) != 0 {
		if err := json.Unmarshal(private, &keys); err != nil {
			t.Fatalf("private state: %v", err)
		}
	}
	var receipt struct{ Stage string }
	if data := keys[name]; len(data) != 0 {
		if err := json.Unmarshal(data, &receipt); err != nil {
			t.Fatalf("private receipt: %v", err)
		}
	}
	return receipt.Stage
}

func TestInstanceGroupReleaseRecoveryStageMatrix(t *testing.T) {
	for _, stage := range []struct {
		name          string
		interruptions []string
		outcomes      []string
	}{
		{"release-planned", []string{"lost read", "timeout"}, []string{"unchanged", "concurrent"}},
		{"release-requested", []string{"lost response", "lost read", "timeout"}, []string{"updating", "complete", "short", "concurrent"}},
		{"release-verifying", []string{"lost response", "lost read", "timeout"}, []string{"complete", "lagging membership", "short", "concurrent"}},
	} {
		testReleaseStageCases(t, stage.name, stage.interruptions, stage.outcomes)
	}
}

func testReleaseStageCases(t *testing.T, stage string, interruptions, outcomes []string) {
	for _, interruption := range interruptions {
		for _, outcome := range outcomes {
			for _, refresh := range []bool{false, true} {
				name := stage + "/" + interruption + "/" + outcome
				if refresh {
					name += "/refresh"
				}
				for _, absent := range []int{http.StatusNotFound, http.StatusGone} {
					t.Run(fmt.Sprintf("%s/%d", name, absent), func(t *testing.T) {
						testReleaseRecoveryStage(t, stage, interruption, outcome, refresh, absent)
					})
				}
			}
		}
	}
}

func testReleaseRecoveryStage(t *testing.T, stage, interruption, outcome string, refresh bool, absent int) {
	t.Helper()
	f := &releaseMatrixPlatform{
		stage: stage, interruption: interruption, absent: absent, desired: 2, held: 2,
		remove: releaseMatrixHost(releaseMatrixNamed, "20000000-0000-4000-8000-000000000001"),
		peer:   releaseMatrixHost(releaseMatrixKept, "20000000-0000-4000-8000-000000000002"),
	}
	wire := retryTransportFunc(func(req *http.Request) (*http.Response, error) {
		return f.roundTrip(t, req)
	})
	run := groupRecoveryProtocol(t, wire, time.Hour)
	// A plan-only interruption is triggered by the first identity read too.
	initial, shrink := run(2), run(1, releaseMatrixNamed)
	prior, private := initial.read(initial.config, nil)
	plan := shrink.plan(prior, private)
	result, before := f.interruptRelease(t, shrink, prior, plan)
	priv := result.private
	f.resumeReleasePlatform(outcome)
	if refresh {
		var complete bool
		prior, priv, complete = f.refreshRelease(t, shrink, result, outcome)
		if complete {
			return
		}
	}
	plan.private = priv
	result = shrink.apply(t.Context(), prior, plan)
	f.assertReleaseRecovery(t, plan, result, before, outcome)
}

const releaseMatrixGroupPath = "/v1/regions/test/projects/test/compute/instance-groups/pig"
const releaseMatrixHostPath = "/v1/regions/test/projects/test/compute/instances"
const releaseMatrixNamed = "inst-20000000000040008000000000000001"
const releaseMatrixKept = "inst-20000000000040008000000000000002"
const releaseMatrixPoolUID = "30000000-0000-4000-8000-000000000000"

type releaseMatrixPlatform struct {
	stage, interruption string
	absent              int
	remove, peer        map[string]any

	requests                                []string
	goneChecks, updatingReads, laggingLists int
	desired, held                           int
	execution, concurrent, inject           bool
	stop                                    context.CancelFunc
}

func releaseMatrixHost(id, uid string) map[string]any {
	return map[string]any{
		"id": id, "uid": uid, "instanceGroupId": "pig", "instanceGroupUuid": identityHeld,
		"nodePool": "hosts", "nodePoolUuid": releaseMatrixPoolUID, "selfLink": releaseMatrixHostPath + "/" + id, "state": "not_provisioned",
	}
}

func (f *releaseMatrixPlatform) snapshot() map[string]any {
	body := deletingGroupBody("active")
	if len(f.requests) != 0 {
		body["updatedAt"] = "2026-10-11T22:08:11Z"
	}
	if f.concurrent {
		body["description"] = "unrelated change"
	}
	if f.execution {
		body["state"], body["executionId"] = "updating", "named-release"
	}
	body["nodePools"] = []any{map[string]any{
		"id": releaseMatrixPoolUID, "nodePool": "hosts", "desiredCount": f.desired, "readyCount": f.held, "notReadyCount": 0,
	}}
	return body
}

func (f *releaseMatrixPlatform) roundTrip(t *testing.T, req *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	switch {
	case req.URL.Path == releaseMatrixGroupPath+"/scale" && req.Method == http.MethodPost:
		return f.postRelease(t, req, w)
	case req.URL.Path == releaseMatrixGroupPath && req.Method == http.MethodGet:
		return f.readGroup(t, req, w)
	case req.URL.Path == releaseMatrixHostPath:
		return f.listHosts(t, req, w)
	case req.URL.Path == releaseMatrixHostPath+"/"+releaseMatrixNamed:
		return f.readNamedHost(t, req, w)
	case req.URL.Path == "/v1/regions/test/projects/test/networking/vpcs":
		writeTestJSON(t, w, http.StatusOK, map[string]any{"items": []any{}})
	default:
		t.Fatalf("unexpected request: %s %s", req.Method, req.URL)
	}
	return w.Result(), nil
}

func (f *releaseMatrixPlatform) postRelease(t *testing.T, req *http.Request, w *httptest.ResponseRecorder) (*http.Response, error) {
	var body struct{ InstancesToDelete []string }
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	f.requests = append(f.requests, body.InstancesToDelete...)
	f.desired, f.execution = 1, true
	if f.inject && f.stage == "release-requested" && f.interruption == "lost response" {
		return f.interrupt(t, req, w)
	}
	answer := f.snapshot()
	omitGroupFixtureLiveCounts(t, answer)
	writeTestJSON(t, w, http.StatusOK, answer)
	return w.Result(), nil
}

func (f *releaseMatrixPlatform) readGroup(t *testing.T, req *http.Request, w *httptest.ResponseRecorder) (*http.Response, error) {
	if f.inject && (f.stage == "release-planned" || (f.stage == "release-requested" && len(f.requests) != 0)) {
		return f.interrupt(t, req, w)
	}
	if f.execution {
		if f.updatingReads == 0 {
			f.execution, f.held = false, 1
		} else {
			f.updatingReads--
		}
	}
	writeTestJSON(t, w, http.StatusOK, f.snapshot())
	return w.Result(), nil
}

func (f *releaseMatrixPlatform) listHosts(t *testing.T, req *http.Request, w *httptest.ResponseRecorder) (*http.Response, error) {
	if f.inject && f.stage == "release-verifying" && f.desired == 1 && f.interruption != "lost response" {
		return f.interrupt(t, req, w)
	}
	rows := []map[string]any{f.peer}
	if f.held == 2 || f.laggingLists > 0 {
		rows = append(rows, f.remove)
	}
	if f.laggingLists > 0 {
		f.laggingLists--
	}
	writeTestJSON(t, w, http.StatusOK, map[string]any{"instances": rows})
	return w.Result(), nil
}

func (f *releaseMatrixPlatform) readNamedHost(t *testing.T, req *http.Request, w *httptest.ResponseRecorder) (*http.Response, error) {
	if f.held == 2 {
		writeTestJSON(t, w, http.StatusOK, f.remove)
	} else if f.inject && f.stage == "release-verifying" {
		return f.interrupt(t, req, w)
	} else {
		f.goneChecks++
		writeTestError(t, w, f.absent, "released")
	}
	return w.Result(), nil
}

func (f *releaseMatrixPlatform) interrupt(t *testing.T, req *http.Request, w *httptest.ResponseRecorder) (*http.Response, error) {
	if f.interruption == "timeout" {
		f.stop()
		<-req.Context().Done()
		return nil, req.Context().Err()
	}
	writeTestError(t, w, http.StatusForbidden, "interrupted release")
	return w.Result(), nil
}

func (f *releaseMatrixPlatform) interruptRelease(t *testing.T, shrink *protocolRun, prior tftypes.Value, plan protoPlan) (applied, int) {
	t.Helper()
	f.inject = true
	ctx, cancel := context.WithCancel(t.Context())
	f.stop = cancel
	result := shrink.apply(ctx, prior, plan)
	cancel()
	f.stop = nil
	f.inject = false
	if errs := diagnosticErrors(result.diags); len(errs) == 0 {
		t.Fatal("the interruption should return an error")
	}
	if got := groupProtocolReceiptStage(t, result.private, "instance_group_release"); got != f.stage {
		t.Fatalf("interruption recorded stage %q, want %q", got, f.stage)
	}
	before := 0
	if f.stage != "release-planned" {
		before = 1
	}
	if len(f.requests) != before {
		t.Fatalf("interrupted release requests = %v, expected %d", f.requests, before)
	}
	return result, before
}

func (f *releaseMatrixPlatform) resumeReleasePlatform(outcome string) {
	switch outcome {
	case "complete":
		f.execution, f.held = false, 1
	case "short":
		f.execution, f.held = false, 2
	case "updating":
		f.updatingReads = 4
	case "lagging membership":
		f.laggingLists = 3
	case "concurrent":
		f.execution, f.concurrent = false, true
	}
}

func (f *releaseMatrixPlatform) refreshRelease(t *testing.T, shrink *protocolRun, result applied, outcome string) (tftypes.Value, []byte, bool) {
	t.Helper()
	prior, priv := shrink.read(result.state, result.private)
	got := groupProtocolReceiptStage(t, priv, "instance_group_release")
	if outcome == "complete" {
		if got != "" || f.goneChecks != 1 || !groupProtocolSize(t, prior).Equal(tftypes.NewValue(tftypes.Number, 1)) {
			t.Fatalf("refresh must verify the released host and retire the receipt: stage %q, gone checks %d", got, f.goneChecks)
		}
		return prior, priv, true
	}
	if got != f.stage {
		t.Fatalf("refresh stage = %q, want %q", got, f.stage)
	}
	return prior, priv, false
}

func (f *releaseMatrixPlatform) assertReleaseRecovery(t *testing.T, plan protoPlan, result applied, before int, outcome string) {
	t.Helper()
	errs := diagnosticErrors(result.diags)
	if outcome == "short" || outcome == "concurrent" {
		if len(errs) == 0 || len(f.requests) != before || !hasGroupProtocolReceipt(t, result.private, "instance_group_release") {
			t.Fatalf("unverified release: writes %v, stage %q, errors %v", f.requests,
				groupProtocolReceiptStage(t, result.private, "instance_group_release"), errs)
		}
		return
	}
	if len(errs) != 0 || !slices.Equal(f.requests, []string{releaseMatrixNamed}) || f.updatingReads != 0 ||
		f.goneChecks != 1 || f.held != 1 || hasGroupProtocolReceipt(t, result.private, "instance_group_release") {
		t.Fatalf("release: writes %v, held %d, gone checks %d, errors %v", f.requests, f.held, f.goneChecks, errs)
	}
	conforms(t, plan.state, result.state)
}

func groupProtocolSize(t *testing.T, state tftypes.Value) tftypes.Value {
	t.Helper()
	at := tftypes.NewAttributePath().WithAttributeName("node_pool").WithElementKeyString("hosts").WithAttributeName("size")
	value, _, err := tftypes.WalkAttributePath(state, at)
	if err != nil {
		t.Fatal(err)
	}
	return requireFixtureType[tftypes.Value](t, value)
}

func omitGroupFixtureLiveCounts(t *testing.T, group map[string]any) {
	t.Helper()
	for _, raw := range requireFixtureType[[]any](t, group["nodePools"]) {
		pool := requireFixtureType[map[string]any](t, raw)
		delete(pool, "readyCount")
		delete(pool, "notReadyCount")
	}
}

func requireFixtureType[T any](t *testing.T, raw any) T {
	t.Helper()
	value, ok := raw.(T)
	if !ok {
		t.Fatalf("expected fixture value of type %T, got %T (%v)", value, raw, raw)
	}
	return value
}
