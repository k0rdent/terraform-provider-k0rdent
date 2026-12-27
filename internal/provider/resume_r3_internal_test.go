package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

const r3UnsettledKey = "create_unsettled"

func r3Marker(t *testing.T, raw []byte) bool {
	t.Helper()
	var keys map[string][]byte
	if err := json.Unmarshal(raw, &keys); err != nil {
		t.Fatal(err)
	}
	var marked bool
	if err := json.Unmarshal(keys[r3UnsettledKey], &marked); err != nil && len(keys[r3UnsettledKey]) != 0 {
		t.Fatal(err)
	}
	return marked
}

func TestStoppedCreateEvidenceSurvivesResumeAndSettles(t *testing.T) {
	for kind := range resumableKinds {
		t.Run(kind, func(t *testing.T) { checkStoppedCreateEvidence(t, kind) })
	}
}

func checkStoppedCreateEvidence(t *testing.T, kind string) {
	t.Helper()
	platform, run, refreshed, resume := startStoppedCreate(t, kind)
	second := stopResumeAgain(t, platform, run, refreshed, resume)
	refreshed, private := run.read(second.state, second.private)
	platform.settle()
	finished := run.apply(context.Background(), refreshed, run.plan(refreshed, private))
	if errs := diagnosticErrors(finished.diags); len(errs) != 0 {
		t.Fatalf("the recorded create didn't finish: %v", errs)
	}
	if got := stateOf(t, finished.state); got != "active" {
		t.Errorf("finished state = %q, want active", got)
	}
	if r3Marker(t, finished.private) {
		t.Error("successful resume retained the unsettled-create marker")
	}
	platform.set("updating")
	_, private = run.read(finished.state, finished.private)
	if r3Marker(t, private) {
		t.Error("an unrelated later operation revived the create marker")
	}
	checkStoppedCreateWrites(t, platform)
}

func startStoppedCreate(t *testing.T, kind string) (*slowPlatform, *protocolRun, tftypes.Value, protoPlan) {
	t.Helper()
	platform, run := resumableRunWithTimeouts(t, kind, nil)
	if kind == "cluster" || kind == "instance group" || kind == "network" || kind == "security group" {
		platform.createState = "updating"
	}
	null := tftypes.NewValue(run.obj, nil)
	// Let the first read confirm the lifecycle state before interrupting the poll.
	first := interruptApplyAfterReads(run, platform, null, run.plan(null, nil), 1)
	if first.state.IsNull() {
		t.Fatal("the stopped create saved no row")
	}
	last := platformState(platform)
	if got := stateOf(t, first.state); got != last {
		t.Errorf("state after the first stop = %q, want last confirmed state %q", got, last)
	}
	if !r3Marker(t, first.private) {
		t.Error("the first stop saved no unsettled-create marker")
	}
	refreshed, private := run.read(first.state, first.private)
	if !r3Marker(t, private) {
		t.Error("refresh discarded the unsettled-create marker")
	}
	resume := run.plan(refreshed, private)
	if resume.state.Equal(refreshed) {
		t.Fatal("the stopped create planned no recovery")
	}
	return platform, run, refreshed, resume
}

func stopResumeAgain(t *testing.T, platform *slowPlatform, run *protocolRun, refreshed tftypes.Value, resume protoPlan) applied {
	t.Helper()
	if kind := run.typeName; kind == ResourceName(clusterResourceSuffix) || kind == ResourceName(instanceGroupResourceSuffix) ||
		kind == ResourceName(networkResourceSuffix) || kind == ResourceName(securityGroupResourceSuffix) {
		platform.set("updating")
	}
	second := interruptedApply(run, platform, refreshed, resume)
	if len(diagnosticErrors(second.diags)) == 0 {
		t.Fatal("the second wait unexpectedly settled")
	}
	if !r3Marker(t, second.private) {
		t.Error("the second stop discarded the unsettled-create marker")
	}
	if got := stateOf(t, second.state); got != platformState(platform) {
		t.Errorf("state after the second stop = %q, want %q", got, platformState(platform))
	}
	return second
}

func checkStoppedCreateWrites(t *testing.T, platform *slowPlatform) {
	t.Helper()
	for _, method := range []string{http.MethodPost, http.MethodPatch, http.MethodPut, http.MethodDelete} {
		want := 0
		if method == http.MethodPost {
			want = 1
		}
		if got := platform.sent(method, ""); got != want {
			t.Errorf("%s requests = %d, want %d", method, got, want)
		}
	}
}

func TestResumeRejectsAChangedUID(t *testing.T) {
	for kind := range resumableKinds {
		t.Run(kind, func(t *testing.T) {
			platform, run := resumableRunWithTimeouts(t, kind, nil)
			first := interruptedCreate(run, platform)
			refreshed, private := run.read(first.state, first.private)
			planned := run.plan(refreshed, private)
			oldUID := protocolPrivateUID(t, private)
			platform.setField("uid", networkRecoveryTestNewUID)
			platform.settle()
			beforeWrites := platform.sent(http.MethodPatch, "")
			got := run.apply(context.Background(), refreshed, planned)
			if len(diagnosticErrors(got.diags)) == 0 {
				t.Errorf("the resume accepted a different UID under the held ID")
			}
			if !got.state.Equal(refreshed) {
				t.Errorf("the identity refusal changed state")
			}
			if got := protocolPrivateUID(t, got.private); got != oldUID {
				t.Errorf("held UID = %q, want original %q", got, oldUID)
			}
			if writes := platform.sent(http.MethodPatch, ""); writes != beforeWrites {
				t.Errorf("the identity refusal sent %d patches", writes-beforeWrites)
			}
		})
	}
}

func TestResumeClassifiesTheFinalRead(t *testing.T) {
	for kind := range resumableKinds {
		t.Run(kind, func(t *testing.T) { checkFinalReadClassification(t, kind) })
	}
}

func checkFinalReadClassification(t *testing.T, kind string) {
	t.Helper()
	platform, run := resumableRunWithTimeouts(t, kind, nil)
	first := interruptedCreate(run, platform)
	refreshed, private := run.read(first.state, first.private)
	planned := run.plan(refreshed, private)
	reads := 0
	platform.setAnswer(func(req *http.Request, body map[string]any) {
		if req.Method != http.MethodGet || !strings.HasSuffix(req.URL.Path, "/"+platform.id) {
			return
		}
		reads++
		activeReads := 1
		if kind == "cluster" {
			activeReads = 2
		}
		if reads > activeReads {
			body["state"] = "failed"
		} else {
			body["state"] = "active"
		}
	})
	got := run.apply(context.Background(), refreshed, planned)
	if len(diagnosticErrors(got.diags)) == 0 {
		t.Errorf("an active poll followed by failed final read reported success")
	}
	if got := stateOf(t, got.state); got != "failed" {
		t.Errorf("recorded state = %q, want the confirmed failed state", got)
	}
	if creates := platform.sent(http.MethodPost, ""); creates != 1 {
		t.Errorf("the final read sent another create, total %d", creates)
	}
}

func TestFileStoreResumeUsesFullReadinessAndFreshOutputs(t *testing.T) {
	t.Run("active but reconciling", checkActiveReconcilingStore)
	t.Run("fresh etag and grant warning", checkFreshStoreReadback)
}

func checkActiveReconcilingStore(t *testing.T) {
	t.Helper()
	platform, run := resumableRunWithTimeouts(t, "file store", nil)
	platform.createState = "active"
	platform.body["reconciling"] = true
	first := interruptedCreate(run, platform)
	if !r3Marker(t, first.private) {
		t.Fatal("the unready active store saved no create marker")
	}
	refreshed, private := run.read(first.state, first.private)
	if !r3Marker(t, private) {
		t.Fatal("refresh treated an active reconciling store as ready")
	}
	planned := run.plan(refreshed, private)
	if planned.state.Equal(refreshed) {
		t.Fatal("the unready active store planned no recovery")
	}
	platform.setField("reconciling", false)
	finished := run.apply(context.Background(), refreshed, planned)
	if errs := diagnosticErrors(finished.diags); len(errs) != 0 {
		t.Fatalf("the ready store didn't finish: %v", errs)
	}
	if r3Marker(t, finished.private) {
		t.Error("the ready store retained its create marker")
	}
}

func checkFreshStoreReadback(t *testing.T) {
	t.Helper()
	platform, run := resumableRunWithTimeouts(t, "file store", nil)
	first := interruptedCreate(run, platform)
	refreshed, private := run.read(first.state, first.private)
	planned := run.plan(refreshed, private)
	var values map[string]tftypes.Value
	if err := planned.state.As(&values); err != nil {
		t.Fatal(err)
	}
	if values["etag"].IsKnown() {
		t.Error("the resume kept the old etag known in the plan")
	}
	platform.setField("etag", "e2")
	platform.setField("consumerStatus", []any{map[string]any{
		"ref": "10.0.0.9", "state": "failed", "stateReason": "QUOTA",
	}})
	platform.settle()
	finished := run.apply(context.Background(), refreshed, planned)
	if errs := diagnosticErrors(finished.diags); len(errs) != 0 {
		t.Fatalf("the resumed store failed: %v", errs)
	}
	if got := stringFromState(t, finished.state, "etag"); got == nil || *got != "e2" {
		t.Errorf("etag = %v, want e2 from confirmed readback", got)
	}
	if text := protoDiagText(finished.diags); !strings.Contains(text, "A consumer's grant did not settle") {
		t.Errorf("the resumed create skipped the grant warning: %s", text)
	}
}

func TestLongerCreateTimeoutStillResumesNestedComputedOutputs(t *testing.T) {
	platform, firstRun := resumableRunWithTimeouts(t, "network", nil)
	platform.createState = "updating"
	first := interruptedCreate(firstRun, platform)
	k := pendingKinds()["network"]
	set := k.plan(t, k.build(&Meta{}))
	run := newProtocolRun(t, platform.serve().URL, networkResourceSuffix, set, map[string]string{"create": "1s", "update": "100ms"})
	refreshed, private := run.read(first.state, first.private)
	planned := run.plan(refreshed, private)
	got := run.apply(context.Background(), refreshed, planned)
	if len(diagnosticErrors(got.diags)) == 0 {
		t.Fatal("raising only timeouts.create skipped the unfinished create wait")
	}
	if !strings.Contains(protoDiagText(got.diags), "waited 1s") {
		t.Errorf("wrong create budget: %s", protoDiagText(got.diags))
	}
	if !r3Marker(t, got.private) {
		t.Error("the stopped wait discarded its create evidence")
	}
}

func TestMixedClusterPlanRecoversBeforeWriting(t *testing.T) {
	platform := hardwarePlatform(t, "cluster")
	platform.createState = "updating"
	run := hardwareRun(t, "cluster", platform, map[string]tftypes.Value{
		onCreateTimeoutAttribute: str(createTimeoutKeeps),
	}, nil)
	first := interruptedCreate(run, platform)
	refreshed, private := run.read(first.state, first.private)
	run.config = withValues(t, run.config, map[string]tftypes.Value{"description": str("changed after the stop")})
	planned := run.plan(refreshed, private)
	before := platform.sent(http.MethodPatch, "")
	stopped := interruptedApply(run, platform, refreshed, planned)
	if len(diagnosticErrors(stopped.diags)) == 0 {
		t.Fatal("the pending cluster didn't wait before its mixed update")
	}
	if writes := platform.sent(http.MethodPatch, ""); writes != before {
		t.Errorf("the mixed plan sent %d patches before recovery", writes-before)
	}
	platform.settle()
	finished := run.apply(context.Background(), refreshed, planned)
	if errs := diagnosticErrors(finished.diags); len(errs) != 0 {
		t.Fatalf("the mixed plan didn't converge after recovery: %v", errs)
	}
	if writes := platform.sent(http.MethodPatch, ""); writes != before+1 {
		t.Errorf("patches after recovery = %d, want one", writes-before)
	}
}

func TestPeeringResumeChecksTheMirror(t *testing.T) {
	platform, run := resumableRunWithTimeouts(t, "VPC peering", nil)
	first := interruptedCreate(run, platform)
	refreshed, private := run.read(first.state, first.private)
	platform.settle()
	finished := run.apply(context.Background(), refreshed, run.plan(refreshed, private))
	if errs := diagnosticErrors(finished.diags); len(errs) != 0 {
		t.Fatalf("the resumed peering failed: %v", errs)
	}
	if text := protoDiagText(finished.diags); !strings.Contains(text, "This peering carries traffic only once the other side is declared") {
		t.Errorf("the resumed peering skipped its mirror warning: %s", text)
	}
}

func TestKeptClusterPollErrorRetainsRecovery(t *testing.T) {
	platform := hardwarePlatform(t, "cluster")
	platform.createState = "updating"
	run := hardwareRun(t, "cluster", platform, map[string]tftypes.Value{
		onCreateTimeoutAttribute: str(createTimeoutKeeps),
	}, nil)
	reads := 0
	platform.answer = func(req *http.Request, _ map[string]any) {
		if req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/c1") {
			reads++
			if reads > 1 {
				platform.refuseRead()
			}
		}
	}
	null := tftypes.NewValue(run.obj, nil)
	first := run.apply(context.Background(), null, run.plan(null, nil))
	if first.state.IsNull() || stateOf(t, first.state) != "updating" {
		t.Fatalf("the kept poll error lost the confirmed updating row: %s", protoDiagText(first.diags))
	}
	if !r3Marker(t, first.private) {
		t.Fatal("the inconclusive poll saved no create marker")
	}
	platform.mu.Lock()
	platform.readFailure = 0
	platform.mu.Unlock()
	refreshed, private := run.read(first.state, first.private)
	planned := run.plan(refreshed, private)
	if planned.state.Equal(refreshed) {
		t.Fatal("a good updating refresh planned no recovery")
	}
}

func TestCreateMarkerClearsOnTerminalReadAndRemoval(t *testing.T) {
	for _, outcome := range []string{"active", "failed", "cancelled", "404", "changed UID"} {
		t.Run(outcome, func(t *testing.T) {
			kind := "network"
			if outcome == "cancelled" {
				kind = "cluster"
			}
			platform, run := resumableRunWithTimeouts(t, kind, nil)
			first := interruptedCreate(run, platform)
			if !r3Marker(t, first.private) {
				t.Fatal("setup has no create marker")
			}
			switch outcome {
			case "active", "failed":
				platform.set(outcome)
			case "cancelled":
				platform.set("failed")
				platform.setField("stateReason", "CANCELLED")
			case "404":
				platform.reap()
			case "changed UID":
				platform.setField("uid", networkRecoveryTestNewUID)
			}
			_, private := run.read(first.state, first.private)
			if r3Marker(t, private) {
				t.Errorf("%s retained the create marker", outcome)
			}
		})
	}
}

func TestUnmarkedUpdatingStateStaysAnOrdinaryUpdate(t *testing.T) {
	platform, run := resumableRunWithTimeouts(t, "network", nil)
	platform.createState = "updating"
	first := interruptedCreate(run, platform)
	refreshed, private := run.read(first.state, legacyUID(t, protocolPrivateUID(t, first.private)))
	if r3Marker(t, private) {
		t.Fatal("the unmarked legacy row gained a create marker")
	}
	if planned := run.plan(refreshed, private); !planned.state.Equal(refreshed) {
		t.Fatal("the unmarked updating row planned create recovery")
	}
}

func platformState(platform *slowPlatform) string {
	platform.mu.Lock()
	defer platform.mu.Unlock()
	return platform.state
}

func TestNetworkResumeKeepsFabricType(t *testing.T) {
	platform, run := resumableRunWithTimeouts(t, "network", nil)
	first := interruptedCreate(run, platform)
	refreshed, private := run.read(first.state, first.private)
	planned := run.plan(refreshed, private)
	prior := recoveryValue(t, refreshed, "type")
	if prior.IsNull() || !prior.IsKnown() {
		t.Fatal("expected the creating network to report its fabric type")
	}
	if got := recoveryValue(t, planned.state, "type"); !got.Equal(prior) {
		t.Errorf("resume planned %v for the immutable network type, want %v", got, prior)
	}
	platform.settle()
	finished := run.apply(t.Context(), refreshed, planned)
	if errs := diagnosticErrors(finished.diags); len(errs) != 0 {
		t.Fatalf("resume failed: %v", errs)
	}
	if got := recoveryValue(t, finished.state, "type"); !got.Equal(prior) {
		t.Errorf("resume changed the network type to %v, want %v", got, prior)
	}
}
