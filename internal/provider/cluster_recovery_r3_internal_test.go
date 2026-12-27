package provider

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// A random create token is the only proof available for a named 504 with no
// configured token. An inconclusive first read must not turn a later object
// with another token and UID into this create's cluster.
func TestCluster504RequiresTheSentTokenAfterAnInconclusiveRead(t *testing.T) {
	for _, first := range []string{"404", "unreadable", "sparse"} {
		t.Run(first, func(t *testing.T) { checkCluster504Identity(t, first) })
	}
}

func checkCluster504Identity(t *testing.T, first string) {
	t.Helper()
	api := newClusterAPI(t)
	reads := 0
	api.answer = func(_ int, id string, w http.ResponseWriter) bool {
		if first == "404" {
			api.hidden[id] = true
		}
		w.WriteHeader(http.StatusGatewayTimeout)
		api.write(w, map[string]any{"error": map[string]any{
			"code": 504, "message": "deadline exceeded",
			"details": []any{map[string]any{"metadata": map[string]any{"clusterId": id}}},
		}})
		return true
	}
	api.readAnswer = func(w http.ResponseWriter) bool {
		reads++
		if reads > 1 {
			api.hidden["c1"] = false
			api.tags["c1"] = map[string]string{createTokenTag(): "another-run"}
			return false
		}
		switch first {
		case "unreadable":
			w.WriteHeader(http.StatusInternalServerError)
			api.write(w, map[string]any{"error": map[string]any{"code": 500, "message": "read failed"}})
			return true
		case "sparse":
			api.write(w, map[string]any{
				"id": "c1", "state": "creating",
				"tags": map[string]string{createTokenTag(): api.sentTokens[0]},
			})
			return true
		default:
			return false
		}
	}

	resp := createCluster(t, api.serve(), "c1")
	if !resp.Diagnostics.HasError() {
		t.Fatalf("the create bound a cluster with another token and UID: %v", resp.Diagnostics)
	}
	if !resp.State.Raw.IsNull() {
		t.Errorf("an inconclusive configured-ID create left a state row: %v", resp.State.Raw)
	}
	if got := diagText(resp.Diagnostics); !strings.Contains(got, "identity") &&
		!strings.Contains(got, "already exists") {
		t.Errorf("the refusal doesn't name the identity failure: %s", got)
	}
}

func TestClusterClaimTransfersItsReceiptBeforeReplacementCleanup(t *testing.T) {
	platform := hardwarePlatform(t, "cluster")
	server := (claimAccessCase{}).server(t, platform.handler())
	k := pendingKinds()["cluster"]
	set := k.plan(t, k.build(&Meta{}))
	set[createTokenAttribute] = str("shared-create-token")
	set[onCreateTimeoutAttribute] = str(createTimeoutKeeps)
	firstRun := newProtocolRun(t, server.URL, clusterResourceSuffix, set, nil)
	secondRun := newProtocolRun(t, server.URL, clusterResourceSuffix, set, nil)
	null := tftypes.NewValue(firstRun.obj, nil)

	first := interruptedCreate(firstRun, platform)
	if errs := diagnosticErrors(first.diags); len(errs) != 0 || first.state.IsNull() {
		t.Fatalf("the initial kept create didn't retain its row: %v", errs)
	}
	oldReceipt, ok := platformReceipt(platform)
	if !ok || oldReceipt == "" {
		t.Fatalf("the initial create has no receipt: %v", oldReceipt)
	}

	secondPlan := secondRun.plan(null, nil)
	stopped := interruptApplyAfterReads(secondRun, platform, null, secondPlan, 1)
	if len(diagnosticErrors(stopped.diags)) == 0 {
		t.Errorf("a claim that couldn't transfer its receipt didn't fail retryably: %s", protoDiagText(stopped.diags))
	}
	if !stopped.state.IsNull() {
		t.Errorf("the stopped replacement claim left a newly claimed row")
	}
	if current, _ := platformReceipt(platform); current != oldReceipt {
		t.Errorf("the stopped claim changed the receipt from %v to %v", oldReceipt, current)
	}

	platform.settle()
	claimed := secondRun.apply(context.Background(), null, secondRun.plan(null, nil))
	if errs := diagnosticErrors(claimed.diags); len(errs) != 0 || stateOf(t, claimed.state) != "active" {
		t.Fatalf("the settled claim didn't converge: %v", errs)
	}
	newReceipt, _ := platformReceipt(platform)
	if newReceipt == oldReceipt || newReceipt == "" {
		t.Fatalf("the successful claim didn't rotate the receipt: old %v, new %v", oldReceipt, newReceipt)
	}
	refreshed, private := secondRun.read(claimed.state, claimed.private)
	unchanged := secondRun.plan(refreshed, private)
	if !unchanged.state.Equal(refreshed) {
		t.Errorf("a claim with no remaining ownership work planned another update")
	}
	beforeDelete := platform.sent(http.MethodDelete, "")
	deposed := firstRun.destroy(first.state, first.private)
	if errs := diagnosticErrors(deposed.diags); len(errs) != 0 {
		t.Fatalf("cleanup of the old state copy failed: %v", errs)
	}
	if deletes := platform.sent(http.MethodDelete, ""); deletes != beforeDelete {
		t.Errorf("cleanup sent %d deletes to the claimed replacement", deletes-beforeDelete)
	}
	if got := platform.sent(http.MethodPost, ""); got != 1 {
		t.Errorf("the retry sent %d total creates, want only the initial POST", got)
	}
}

func TestClusterDestroyBusySettingChangesWithoutRecovery(t *testing.T) {
	for _, keep := range []bool{false, true} {
		t.Run(map[bool]string{false: "ordinary untaint", true: "keep"}[keep], func(t *testing.T) {
			checkDestroyBusySetting(t, keep)
		})
	}
}

func checkDestroyBusySetting(t *testing.T, keep bool) {
	t.Helper()
	platform := hardwarePlatform(t, "cluster")
	extra := map[string]tftypes.Value{}
	if keep {
		extra[onCreateTimeoutAttribute] = str(createTimeoutKeeps)
	}
	run := hardwareRun(t, "cluster", platform, extra, nil)
	null := tftypes.NewValue(run.obj, nil)
	first := interruptApplyAfterReads(run, platform, null, run.plan(null, nil), 1)
	if first.state.IsNull() {
		t.Fatal("the stopped create saved no row")
	}
	refreshed, private := run.read(first.state, first.private)
	run.config = withValues(t, run.config, map[string]tftypes.Value{onDestroyBusyAttribute: str(destroyWaits)})
	planned := run.plan(refreshed, private)
	beforeWrites := platform.sent(http.MethodPatch, "")
	got := run.apply(context.Background(), refreshed, planned)
	if errs := diagnosticErrors(got.diags); len(errs) != 0 {
		t.Errorf("the settings-only apply waited for recovery: %v", errs)
	}
	if !recoveryValue(t, got.state, onDestroyBusyAttribute).Equal(str(destroyWaits)) {
		t.Error("busy setting was not saved")
	}
	if stateOf(t, got.state) != "creating" {
		t.Errorf("state = %q, want the last confirmed creating state", stateOf(t, got.state))
	}
	if writes := platform.sent(http.MethodPatch, ""); writes != beforeWrites {
		t.Errorf("the settings-only apply sent %d patches", writes-beforeWrites)
	}
	if creates := platform.sent(http.MethodPost, ""); creates != 1 {
		t.Errorf("the settings-only apply sent another create, total %d", creates)
	}
}

func TestStoppedClusterClaimChecksInputsBeforeRecording(t *testing.T) {
	for _, state := range []string{"creating", "failed"} {
		for _, tc := range []claimAccessCase{
			{name: "security-groups", plant: func(body map[string]any) { body["securityGroups"] = []any{"sg-planted-open"} }, says: "`security_groups`"},
			{name: "storage-ceiling", plant: func(body map[string]any) { body["storage"] = map[string]any{"ceilingGiB": 500} }, says: "`storage_ceiling_gib`"},
			{name: "ssh-user", listing: `[{"username":"planted","sudo":"ALL=(ALL) NOPASSWD:ALL"}]`, says: "`ssh_access`"},
			{name: "ssh-listing-missing", status: http.StatusNotFound, listing: `{"code":"not_found","message":"no such route"}`, says: "recovered by import"},
		} {
			t.Run(state+"/"+tc.name, func(t *testing.T) { checkStoppedClusterClaimInputs(t, state, tc) })
		}
	}
}

func checkStoppedClusterClaimInputs(t *testing.T, state string, tc claimAccessCase) {
	t.Helper()
	platform := hardwarePlatform(t, "cluster")
	platform.body["tags"] = map[string]string{createTokenTag(): "operator-token"}
	if tc.plant != nil {
		tc.plant(platform.body)
	}
	platform.set(state)
	server := tc.server(t, platform.handler())
	k := pendingKinds()["cluster"]
	set := k.plan(t, k.build(&Meta{}))
	set[createTokenAttribute] = str("operator-token")
	set[onCreateTimeoutAttribute] = str(createTimeoutKeeps)
	run := newProtocolRun(t, server.URL, clusterResourceSuffix, set, nil)
	null := tftypes.NewValue(run.obj, nil)
	got := run.apply(context.Background(), null, run.plan(null, nil))

	if !got.state.IsNull() {
		t.Errorf("a stopped claim with %s reached state", tc.name)
	}
	errs := strings.Join(diagnosticErrors(got.diags), "\n")
	if !strings.Contains(errs, tc.says) || !strings.Contains(errs, "terraform import") {
		t.Errorf("want a refusal naming %s with import advice, got %q", tc.says, errs)
	}
	if writes := platform.sent(http.MethodPatch, ""); writes != 0 {
		t.Errorf("sent %d receipt writes before the input checks", writes)
	}
}
