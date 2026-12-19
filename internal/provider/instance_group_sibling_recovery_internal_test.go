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
)

func TestReview3SiblingSupersessionStrandsShortPool(t *testing.T) {
	testSiblingRecovery(t, 2, "", "", "", false)
}

func TestInstanceGroupSiblingRecoveryStageMatrix(t *testing.T) {
	for _, held := range []int{1, 2} {
		t.Run(fmt.Sprintf("%d held", held), func(t *testing.T) {
			for _, point := range []struct {
				stage         string
				interruptions []string
				outcomes      []string
			}{
				{"requested", []string{"lost response", "lost read", "timeout"}, []string{"settled", "updating", "concurrent"}},
				{"settled-short", []string{"lost read", "timeout"}, []string{"settled", "concurrent"}},
				{"correction-requested", []string{"lost response"}, []string{"settled", "concurrent"}},
				{"corrected", []string{"lost read", "timeout"}, []string{"settled", "concurrent"}},
				{"follow-on-requested", []string{"lost response", "lost read", "timeout"}, []string{"settled", "updating", "concurrent"}},
				{"later requested", []string{"lost response", "lost read", "timeout"}, []string{"settled", "updating", "concurrent"}},
			} {
				testSiblingStageCases(t, held, point.stage, point.interruptions, point.outcomes)
			}
		})
	}
}

func testSiblingStageCases(t *testing.T, held int, stage string, interruptions, outcomes []string) {
	for _, interruption := range interruptions {
		for _, outcome := range outcomes {
			for _, refresh := range []bool{false, true} {
				name := stage + "/" + interruption + "/" + outcome
				if refresh {
					name += "/refresh"
				}
				t.Run(name, func(t *testing.T) {
					testSiblingRecovery(t, held, stage, interruption, outcome, refresh)
				})
			}
		}
	}
}

func testSiblingRecovery(t *testing.T, shortHeld int, stage, interruption, outcome string, refresh bool) {
	t.Helper()
	platform := &siblingMatrixPlatform{
		shortHeld: shortHeld, interruption: interruption, revision: 10,
		interruptedCall: map[string]int{
			"requested": 1, "correction-requested": 2, "corrected": 2, "follow-on-requested": 3, "later requested": 4,
		}[stage],
		pools: map[string]*siblingPoolCounts{
			"workers": {1, 1, "30000000-0000-4000-8000-000000000000"},
			"sibling": {1, 1, "30000000-0000-4000-8000-000000000001"},
		},
	}
	wire := retryTransportFunc(func(req *http.Request) (*http.Response, error) {
		return platform.roundTrip(t, req)
	})
	run := groupRecoveryPoolsProtocol(t, wire, time.Hour)
	initial := run(map[string]int{"workers": 1, "sibling": 1})
	prior, private := initial.read(initial.config, nil)
	f := &siblingRecoveryRun{
		siblingMatrixPlatform: platform,
		stage:                 stage, outcome: outcome, refresh: refresh,
		want: []siblingScaleRequest{{"workers", 3}, {"workers", shortHeld}, {"sibling", 2}, {"workers", 3}},
		run:  run, prior: prior, private: private,
	}
	grow := run(map[string]int{"workers": 3, "sibling": 1})
	accept := run(map[string]int{"workers": shortHeld, "sibling": 2})
	later := run(map[string]int{"workers": 3, "sibling": 2})
	short, ok := f.growThenAcceptSibling(t, grow, accept)
	if !ok {
		return
	}
	f.assertStage(t, short, "", 3)
	workers, sibling := f.pools["workers"], f.pools["sibling"]
	if workers.desired != f.shortHeld || workers.held != f.shortHeld || sibling.desired != 2 || sibling.held != 2 {
		t.Fatalf("sibling apply left workers %+v and sibling %+v", workers, sibling)
	}
	f.prior, f.private = short.state, short.private
	result := f.apply(t, later)
	if f.stage == "later requested" {
		f.assertStage(t, result, "requested", 4)
		var ok bool
		result, ok = f.resume(t, result, later)
		if !ok {
			return
		}
	}
	f.assertRecoveredSiblingGrowth(t, result)
}

const siblingMatrixGroupPath = "/v1/regions/test/projects/test/compute/instance-groups/pig"
const siblingGrowthReceipt = "instance_group_growth"

type siblingPoolCounts struct {
	desired, held int
	uid           string
}

type siblingScaleRequest struct {
	NodePool string
	Size     int
}

type siblingMatrixPlatform struct {
	shortHeld       int
	interruptedCall int
	interruption    string
	pools           map[string]*siblingPoolCounts

	requests                                        []siblingScaleRequest
	pending                                         *siblingScaleRequest
	reason                                          string
	readInterrupted, concurrent, verifiedCorrection bool
	updatingReads, revision                         int
	stop                                            context.CancelFunc
}

func (f *siblingMatrixPlatform) snapshot() map[string]any {
	body := deletingGroupBody("active")
	body["updatedAt"] = fmt.Sprintf("2026-10-11T22:08:%02dZ", f.revision)
	if f.pending != nil {
		body["state"], body["executionId"] = "updating", fmt.Sprintf("scale-%d", f.revision)
	} else if f.reason != "" {
		body["stateReason"] = f.reason
	}
	if f.concurrent {
		body["description"] = "changed independently"
	}
	var rows []any
	for _, name := range []string{"workers", "sibling"} {
		pool := f.pools[name]
		rows = append(rows, map[string]any{
			"id": pool.uid, "nodePool": name, "desiredCount": pool.desired,
			"readyCount": pool.held, "notReadyCount": 0,
		})
	}
	body["nodePools"] = rows
	return body
}

func (f *siblingMatrixPlatform) settle() {
	if f.pending != nil {
		f.pools[f.pending.NodePool].held = f.pending.Size
		f.pending, f.reason = nil, ""
		if len(f.requests) == 1 {
			f.pools["workers"].held, f.reason = f.shortHeld, "TIMEOUT"
		}
		f.revision++
	}
}

func (f *siblingMatrixPlatform) roundTrip(t *testing.T, req *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	switch {
	case req.URL.Path == siblingMatrixGroupPath+"/scale" && req.Method == http.MethodPost:
		return f.postScale(t, req, w)
	case req.URL.Path == siblingMatrixGroupPath && req.Method == http.MethodGet:
		return f.readGroup(t, req, w)
	case req.URL.Path == "/v1/regions/test/projects/test/networking/vpcs":
		writeTestJSON(t, w, http.StatusOK, map[string]any{"items": []any{}})
	default:
		t.Fatalf("unexpected request: %s %s", req.Method, req.URL)
	}
	return w.Result(), nil
}

func (f *siblingMatrixPlatform) postScale(t *testing.T, req *http.Request, w *httptest.ResponseRecorder) (*http.Response, error) {
	var body struct{ NodePools []siblingScaleRequest }
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil || len(body.NodePools) != 1 {
		t.Fatalf("expected one pool per scale request, got %v, %v", body, err)
	}
	change := body.NodePools[0]
	pool := f.pools[change.NodePool]
	if pool == nil || (pool.desired != pool.held && change.Size != pool.held) {
		t.Fatalf("scale without count correction: %+v, pool %+v", change, pool)
	}
	f.requests = append(f.requests, change)
	f.revision++
	pool.desired = change.Size
	if change.Size != pool.held {
		f.pending = &change
	}
	if len(f.requests) == f.interruptedCall {
		if f.interruption == "lost response" {
			writeTestError(t, w, http.StatusForbidden, "lost scale response")
			return w.Result(), nil
		}
		f.readInterrupted = true
	}
	writeTestJSON(t, w, http.StatusOK, f.scaleAnswer(t))
	return w.Result(), nil
}

func (f *siblingMatrixPlatform) scaleAnswer(t *testing.T) map[string]any {
	t.Helper()
	answer := f.snapshot()
	if f.pending != nil {
		omitGroupFixtureLiveCounts(t, answer)
	}
	return answer
}

func (f *siblingMatrixPlatform) readGroup(t *testing.T, req *http.Request, w *httptest.ResponseRecorder) (*http.Response, error) {
	if f.readInterrupted {
		if f.interruption == "timeout" {
			f.stop()
			<-req.Context().Done()
			return nil, req.Context().Err()
		}
		writeTestError(t, w, http.StatusForbidden, "lost group read")
		return w.Result(), nil
	}
	if f.updatingReads == 0 {
		f.settle()
	} else {
		f.updatingReads--
	}
	if len(f.requests) == 2 && f.pools["workers"].desired == f.shortHeld && f.pools["workers"].held == f.shortHeld {
		f.verifiedCorrection = true
	}
	writeTestJSON(t, w, http.StatusOK, f.snapshot())
	return w.Result(), nil
}

type siblingRecoveryRun struct {
	*siblingMatrixPlatform
	stage, outcome string
	refresh        bool
	want           []siblingScaleRequest
	run            func(map[string]int, ...string) *protocolRun
	prior          tftypes.Value
	private        []byte
}

func (f *siblingRecoveryRun) apply(t *testing.T, config *protocolRun) applied {
	return f.applyPlanned(t, config, config.plan(f.prior, f.private))
}

func (f *siblingRecoveryRun) applyAfterShortGrowth(t *testing.T, config *protocolRun) applied {
	plan := config.plan(f.prior, f.private)
	if f.stage == "settled-short" {
		f.readInterrupted = true
	}
	return f.applyPlanned(t, config, plan)
}

func (f *siblingRecoveryRun) applyPlanned(t *testing.T, config *protocolRun, plan protoPlan) applied {
	ctx, cancel := context.WithCancel(t.Context())
	f.stop = cancel
	result := config.apply(ctx, f.prior, plan)
	cancel()
	f.stop = nil
	return result
}

func (f *siblingRecoveryRun) assertStage(t *testing.T, result applied, expected string, writes int) {
	t.Helper()
	got := groupProtocolReceiptStage(t, result.private, siblingGrowthReceipt)
	errs := diagnosticErrors(result.diags)
	if got != expected || (len(errs) != 0) != (expected != "") || !slices.Equal(f.requests, f.want[:writes]) {
		t.Fatalf("requests %v, want %v, stage %q, want %q, errors %v", f.requests, f.want[:writes], got, expected, errs)
	}
}

func (f *siblingRecoveryRun) resume(t *testing.T, result applied, config *protocolRun) (applied, bool) {
	t.Helper()
	f.readInterrupted = false
	f.concurrent = f.outcome == "concurrent"
	if f.outcome == "updating" {
		f.updatingReads = 4
	} else {
		f.settle()
	}
	f.prior, f.private = result.state, result.private
	if f.refresh {
		f.refreshSiblingRecovery(t, config)
	}
	if f.concurrent {
		// Force an update even if refresh saw the full target counts.
		switch f.stage {
		case "follow-on-requested":
			config = f.run(map[string]int{"workers": f.shortHeld, "sibling": 3})
		case "later requested":
			config = f.run(map[string]int{"workers": 4, "sibling": 2})
		}
	}
	before := len(f.requests)
	result = f.apply(t, config)
	if f.concurrent {
		if errs := diagnosticErrors(result.diags); len(errs) == 0 || len(f.requests) != before ||
			!hasGroupProtocolReceipt(t, result.private, siblingGrowthReceipt) {
			t.Fatalf("unrelated change: requests %v, stage %q, errors %v",
				f.requests, groupProtocolReceiptStage(t, result.private, siblingGrowthReceipt), errs)
		}
		return result, false
	}
	return result, true
}

func (f *siblingRecoveryRun) refreshSiblingRecovery(t *testing.T, config *protocolRun) {
	f.prior, f.private = config.read(f.prior, f.private)
	if f.stage == "requested" && f.outcome == "updating" {
		if got := groupProtocolReceiptStage(t, f.private, siblingGrowthReceipt); f.pending == nil || got != f.stage {
			t.Fatalf("refresh during the original growth: pending %v, stage %q, want %q", f.pending, got, f.stage)
		}
		// Refresh reports desired counts while the group is updating.
		// Wait for a settled held count before planning to accept it.
		f.updatingReads = 0
		f.settle()
		f.prior, f.private = config.read(f.prior, f.private)
	}
}

func (f *siblingRecoveryRun) growThenAcceptSibling(t *testing.T, grow, accept *protocolRun) (applied, bool) {
	t.Helper()
	short := f.apply(t, grow)
	if f.stage == "requested" {
		f.assertStage(t, short, f.stage, 1)
		var ok bool
		short, ok = f.resume(t, short, accept)
		if !ok {
			return short, false
		}
	} else {
		f.assertStage(t, short, "settled-short", 1)
		f.prior, f.private = short.state, short.private
		short = f.applyAfterShortGrowth(t, accept)
		if f.stage == "settled-short" || f.stage == "correction-requested" || f.stage == "corrected" || f.stage == "follow-on-requested" {
			f.assertStage(t, short, f.stage, max(1, f.interruptedCall))
			var ok bool
			short, ok = f.resume(t, short, accept)
			if !ok {
				return short, false
			}
		}
	}
	return short, true
}

func (f *siblingRecoveryRun) assertRecoveredSiblingGrowth(t *testing.T, result applied) {
	t.Helper()
	f.assertStage(t, result, "", 4)
	if !f.verifiedCorrection {
		t.Fatal("the correction needs a live read before sibling growth")
	}
	for name, pool := range f.pools {
		at := tftypes.NewAttributePath().WithAttributeName("node_pool").WithElementKeyString(name).WithAttributeName("size")
		value, _, err := tftypes.WalkAttributePath(result.state, at)
		if err != nil || !requireFixtureType[tftypes.Value](t, value).Equal(tftypes.NewValue(tftypes.Number, pool.held)) || pool.desired != pool.held {
			t.Fatalf("%s: state %v, desired %d, held %d, error %v", name, value, pool.desired, pool.held, err)
		}
	}
}
