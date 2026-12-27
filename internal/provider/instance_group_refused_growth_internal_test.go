package provider

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/instancegroup"
)

func TestForeignShortGrowthAfterRefusedResend(t *testing.T) {
	for _, status := range []int{http.StatusUnprocessableEntity, http.StatusConflict} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			f := &refusedGrowthPlatform{refusal: status, desired: 1, held: 1, settledHeld: 2, revision: 10}
			grow, prior, private := refusedGrowthRun(t, f)

			first := grow.apply(t.Context(), prior, grow.plan(prior, private))
			checkLostGrowthAnswer(t, first, f.writes)

			second := grow.apply(t.Context(), first.state, grow.plan(first.state, first.private))
			if errs := diagnosticErrors(second.diags); len(errs) == 0 || !slices.Equal(f.writes, []int{3, 3}) {
				t.Fatalf("refused resend: writes %v, errors %v", f.writes, errs)
			}

			// The foreign operation settled at desired=3, held=2. That isn't
			// the target and wasn't proved to be this apply's operation. The
			// next apply must preserve the refusal without correcting or growing.
			before := slices.Clone(f.writes)
			third := grow.apply(t.Context(), second.state, grow.plan(second.state, second.private))
			if !slices.Equal(f.writes, before) {
				t.Fatalf("foreign short result authorized further writes: before %v, after %v, errors %v",
					before, f.writes, diagnosticErrors(third.diags))
			}
			checkRefusedGrowthReceipt(t, second)
			checkRefusedGrowthReceipt(t, third)
			_, refreshed := grow.read(third.state, third.private)
			if !bytes.Equal(refusedGrowthReceiptBytes(t, refreshed), refusedGrowthReceiptBytes(t, third.private)) {
				t.Fatal("refresh changed the refused growth receipt")
			}
		})
	}
}

func checkLostGrowthAnswer(t *testing.T, response applied, writes []int) {
	t.Helper()
	if errs := diagnosticErrors(response.diags); len(errs) == 0 || !slices.Equal(writes, []int{3}) {
		t.Fatalf("lost answer: writes %v, errors %v", writes, errs)
	}
	if stage := groupProtocolReceiptStage(t, response.private, groupGrowthKey.name); stage != "requested" {
		t.Fatalf("lost answer stage = %q, want requested", stage)
	}
}

func checkRefusedGrowthReceipt(t *testing.T, response applied) {
	t.Helper()
	if !strings.Contains(protoDiagText(response.diags), "Plan again with refresh on") {
		t.Fatalf("missing refresh advice: %v", diagnosticErrors(response.diags))
	}
	var receipt groupGrowthReceipt
	if err := json.Unmarshal(refusedGrowthReceiptBytes(t, response.private), &receipt); err != nil {
		t.Fatalf("refused growth receipt: %v", err)
	}
	if receipt.Stage != scaleRequested || !receipt.ResendRefused || receipt.Admission.Execution != "" {
		t.Fatalf("refusal changed the growth admission: %+v", receipt)
	}
}

func refusedGrowthReceiptBytes(t *testing.T, private []byte) []byte {
	t.Helper()
	var keys map[string][]byte
	if err := json.Unmarshal(private, &keys); err != nil {
		t.Fatalf("private state: %v", err)
	}
	return keys[groupGrowthKey.name]
}

func TestRefusedShortGrowthMatchesRecordedAdmission(t *testing.T) {
	receipt := groupGrowthReceipt{
		Stage: scaleRequested, ResendRefused: true, Admission: groupScaleAdmission{Execution: "recorded"},
		Before:  groupScaleObservation{Pools: map[string]groupPoolObservation{"hosts": {Desired: 1, Held: 1, Observed: true}}},
		Targets: map[string]int64{"hosts": 3},
	}
	live := groupScaleObservation{Reason: "TIMEOUT", Pools: map[string]groupPoolObservation{
		"hosts": {Desired: 3, Held: 2, Observed: true},
	}}
	for _, execution := range []string{"recorded", "foreign", ""} {
		t.Run(execution, func(t *testing.T) {
			group := &instancegroup.Group{}
			group.State = new(k0rdent.InstanceGroupStateActive)
			group.ExecutionId = &execution
			got, err := receipt.inspectRefusedGrowth(group, live)
			if execution == "recorded" {
				if err != nil || got.Stage != scaleSettledShort {
					t.Fatalf("matching admission: stage %q, error %v", got.Stage, err)
				}
				return
			}
			if err == nil || got.Stage != scaleRequested {
				t.Fatalf("unverified admission: stage %q, error %v", got.Stage, err)
			}
		})
	}
}

func TestForeignTargetAfterRefusedResend(t *testing.T) {
	for _, status := range []int{http.StatusUnprocessableEntity, http.StatusConflict} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			f := &refusedGrowthPlatform{refusal: status, desired: 1, held: 1, settledHeld: 3, revision: 10}
			grow, prior, private := refusedGrowthRun(t, f)

			first := grow.apply(t.Context(), prior, grow.plan(prior, private))
			checkLostGrowthAnswer(t, first, f.writes)
			second := grow.apply(t.Context(), first.state, grow.plan(first.state, first.private))
			if errs := diagnosticErrors(second.diags); len(errs) != 0 || !slices.Equal(f.writes, []int{3, 3}) {
				t.Fatalf("foreign target completion: writes %v, errors %v", f.writes, errs)
			}
			if f.desired != 3 || f.held != 3 || hasGroupProtocolReceipt(t, second.private, "instance_group_growth") {
				t.Fatalf("target wasn't credited: desired %d, held %d, private %s", f.desired, f.held, second.private)
			}
		})
	}
}

func TestMissingPoolCountFailsClosed(t *testing.T) {
	before := groupScaleObservation{Pools: map[string]groupPoolObservation{
		"hosts": {Desired: 1, Held: 1, Observed: true},
	}}
	receipt := groupGrowthReceipt{Before: before, Targets: map[string]int64{"hosts": 3}}
	missing := groupScaleObservation{Pools: map[string]groupPoolObservation{
		"hosts": {Desired: 3, Observed: false},
	}}
	if _, err := receipt.compareRequestedGrowthPools(missing, true); err == nil {
		t.Fatal("active growing pool with omitted live counts was accepted")
	}

	atTarget := groupScaleObservation{Pools: map[string]groupPoolObservation{
		"hosts": {Desired: 3, Held: 3, Observed: true},
	}}
	short, err := receipt.compareRequestedGrowthPools(atTarget, true)
	if err != nil || short {
		t.Fatalf("observed target wasn't credited: short %v, err %v", short, err)
	}
}

func refusedGrowthRun(t *testing.T, f *refusedGrowthPlatform) (*protocolRun, tftypes.Value, []byte) {
	t.Helper()
	wire := retryTransportFunc(func(req *http.Request) (*http.Response, error) {
		return f.roundTrip(t, req)
	})
	run := groupRecoveryProtocol(t, wire, time.Second)
	initial := run(1)
	prior, private := initial.read(initial.config, nil)
	return run(3), prior, private
}

type refusedGrowthPlatform struct {
	refusal     int
	settledHeld int

	desired, held, revision int
	reason, execution       string
	foreignReads            int
	writes                  []int
}

func (f *refusedGrowthPlatform) snapshot() map[string]any {
	body := deletingGroupBody("active")
	body["updatedAt"] = fmt.Sprintf("2026-10-11T22:08:%02dZ", f.revision)
	if f.reason != "" {
		body["stateReason"] = f.reason
	}
	if f.execution != "" {
		body["state"], body["executionId"] = "updating", f.execution
	}
	body["nodePools"] = []any{map[string]any{
		"id": "30000000-0000-4000-8000-000000000000", "nodePool": "hosts", "desiredCount": f.desired,
		"readyCount": f.held, "notReadyCount": 0,
	}}
	return body
}

func (f *refusedGrowthPlatform) roundTrip(t *testing.T, req *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	switch {
	case req.URL.Path == growthMatrixGroupPath+"/scale" && req.Method == http.MethodPost:
		return f.post(t, req, w)
	case req.URL.Path == growthMatrixGroupPath && req.Method == http.MethodGet:
		if f.execution == "foreign" {
			if f.foreignReads != 0 {
				f.execution, f.held = "", f.settledHeld
				f.revision++
				if f.held < f.desired {
					f.reason = "TIMEOUT"
				}
			}
			f.foreignReads++
		}
		writeTestJSON(t, w, http.StatusOK, f.snapshot())
	case req.URL.Path == "/v1/regions/test/projects/test/networking/vpcs":
		writeTestJSON(t, w, http.StatusOK, map[string]any{"items": []any{}})
	default:
		t.Fatalf("unexpected request: %s %s", req.Method, req.URL)
	}
	return w.Result(), nil
}

func (f *refusedGrowthPlatform) post(t *testing.T, req *http.Request, w *httptest.ResponseRecorder) (*http.Response, error) {
	t.Helper()
	var body struct{ NodePools []struct{ Size int } }
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil || len(body.NodePools) != 1 {
		t.Fatalf("bad scale payload: %v, %v", body, err)
	}
	size := body.NodePools[0].Size
	f.writes = append(f.writes, size)
	switch len(f.writes) {
	case 1:
		// The response is lost without any observable platform change.
		writeTestError(t, w, http.StatusForbidden, "lost scale response")
	case 2:
		// Another writer starts between the write permit and this resend.
		f.desired, f.reason = size, ""
		f.revision++
		if f.refusal == http.StatusConflict {
			f.execution, f.foreignReads = "foreign", 0
		} else {
			f.held = f.settledHeld
			if f.held < f.desired {
				f.reason = "TIMEOUT"
			}
		}
		writeTestError(t, w, f.refusal, "refused resend")
	default:
		f.desired, f.held, f.execution = size, size, ""
		f.revision++
		if size == 2 {
			writeTestJSON(t, w, http.StatusOK, f.snapshot())
			break
		}
		answer := f.snapshot()
		answer["state"], answer["executionId"] = "updating", "provider-follow-on"
		omitGroupFixtureLiveCounts(t, answer)
		writeTestJSON(t, w, http.StatusOK, answer)
	}
	return w.Result(), nil
}
