package provider

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

const refreshSuccessToken = "durable-token"

// A later failed read mustn't revive an execution that refresh saw succeed.
func TestClusterSuccessRefreshRetiresPendingCreate(t *testing.T) {
	t.Parallel()
	checkClusterSuccessRefresh(t, refreshSuccessKeys(t), pendingExecution)
}

func TestClusterSuccessRefreshBlocksLegacyFallback(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		current   bool
		completed bool
	}{
		{"legacy pending", false, false},
		{"pending in both records", true, false},
		{"legacy failure behind a pending record", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			keys := refreshSuccessKeys(t)
			if !tc.current {
				delete(keys, createRecordKey.name)
				delete(keys, tagsKey.name)
			}
			addRefreshSuccessLegacy(t, keys, tc.completed)
			checkClusterSuccessRefresh(t, keys, pendingExecution)
		})
	}
}

func TestClusterSuccessRefreshBlocksPartialMigrationFallback(t *testing.T) {
	t.Parallel()
	keys := refreshSuccessKeys(t)
	addRefreshSuccessLegacy(t, keys, false)
	// The current record carries ownership. Only the old key names the execution.
	held := refreshSuccessRecord()
	held.Execution = ""
	if ds := createRecordKey.set(t.Context(), keys, held); ds.HasError() {
		t.Fatal(ds)
	}
	if got := legacyCreateRecord(t.Context(), keys, identityHeld); got != refreshSuccessRecord() {
		t.Fatalf("expected the legacy record to carry the pending execution, got %+v", got)
	}
	runClusterSuccessRefresh(t, keys, pendingExecution, held)
}

func TestClusterSuccessRefreshPreservesUnrelatedPendingCreate(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"current", "legacy"} {
		t.Run(name, func(t *testing.T) {
			keys := refreshSuccessKeys(t)
			if name == "legacy" {
				delete(keys, createRecordKey.name)
				delete(keys, tagsKey.name)
				addRefreshSuccessLegacy(t, keys, false)
			}
			checkClusterSuccessRefresh(t, keys, "other-execution")
		})
	}
}

func refreshSuccessRecord() createRecord {
	return createRecord{UID: identityHeld, TokenSent: true, TagDigest: tokenDigest(refreshSuccessToken), Execution: pendingExecution}
}

func refreshSuccessKeys(t *testing.T) memPrivate {
	t.Helper()
	keys := memPrivate{}
	ctx := t.Context()
	if ds := recordUID(ctx, keys, identityHeld); ds.HasError() {
		t.Fatal(ds)
	}
	if ds := tagsKey.set(ctx, keys, proofFor(refreshSuccessToken, "")); ds.HasError() {
		t.Fatal(ds)
	}
	if ds := createRecordKey.set(ctx, keys, refreshSuccessRecord()); ds.HasError() {
		t.Fatal(ds)
	}
	return keys
}

func addRefreshSuccessLegacy(t *testing.T, keys memPrivate, completed bool) {
	t.Helper()
	ctx := t.Context()
	record := createRecord{UID: identityHeld, Execution: pendingExecution}
	key := legacyPendingCreateKey
	if completed {
		record.CompletedAt = pendingCompleted
		key = legacyFailedCreateKey
	}
	if ds := key.set(ctx, keys, record); ds.HasError() {
		t.Fatal(ds)
	}
	if ds := legacyCreateTokenKey.set(ctx, keys, true); ds.HasError() {
		t.Fatal(ds)
	}
	if ds := legacyCreateTagKey.set(ctx, keys, tokenDigest(refreshSuccessToken)); ds.HasError() {
		t.Fatal(ds)
	}
}

func checkClusterSuccessRefresh(t *testing.T, keys memPrivate, execution string) {
	t.Helper()
	want := refreshSuccessRecord()
	if got := loadCreateRecord(t.Context(), keys, identityHeld); got != want {
		t.Fatalf("expected the original pending create before refresh, got %+v", got)
	}
	runClusterSuccessRefresh(t, keys, execution, want)
}

func runClusterSuccessRefresh(t *testing.T, keys memPrivate, execution string, want createRecord) {
	t.Helper()
	active := func(body map[string]any) {
		body["state"] = settledState
		body["tags"] = map[string]any{createTokenTag(): refreshSuccessToken}
		body["operation"] = map[string]any{"executionId": execution, "status": "succeeded", "completedAt": pendingCompleted.Format(time.RFC3339)}
	}
	p := &keptPlatform{reads: []func(map[string]any){active, failedWithLegacyToken}}
	t.Cleanup(func() {
		if writes := p.sent(); len(writes) != 0 {
			t.Errorf("refresh and plan sent writes: %v", writes)
		}
	})
	run := newProtocolRun(t, p.server(t).URL, clusterResourceSuffix, map[string]tftypes.Value{
		"id": str("c1"), "cluster_type": str("/v1/regions/test/compute/cluster-types/test"),
		"display_name": str("old"), "node_pool": workersValue(1), onCreateTimeoutAttribute: str(createTimeoutKeeps),
	}, map[string]string{"create": "5s", "update": "5s", "delete": "5s"})
	prior, _ := failedClusterPrior(t, run)
	raw, err := json.Marshal(keys)
	if err != nil {
		t.Fatal(err)
	}
	fresh, private := run.read(prior, raw)
	if execution == pendingExecution {
		want.Execution = ""
	}
	checkRefreshSuccessRow(t, fresh, private, settledState, want)
	if execution != pendingExecution {
		return
	}

	// Use the returned private state unchanged. Legacy recovery can run again
	// when the same UID, execution and completion time appear on a failed read.
	failed, after := run.read(fresh, private)
	checkRefreshSuccessRow(t, failed, after, failedState, want)
	plan := run.plan(failed, after)
	if len(plan.replace) != 0 || recoveryValue(t, plan.state, nameState).IsKnown() {
		t.Errorf("expected an in-place wait after the contradictory failure, got replacement paths %v and warnings %v", plan.replace, plan.warnings)
	}
}

func checkRefreshSuccessRow(t *testing.T, state tftypes.Value, raw []byte, lifecycle string, want createRecord) {
	t.Helper()
	if got := stateOf(t, state); got != lifecycle {
		t.Fatalf("refresh returned %q, want %q", got, lifecycle)
	}
	if !recoveryValue(t, state, "uid").Equal(str(identityHeld)) || protocolPrivateUID(t, raw) != identityHeld {
		t.Fatal("refresh lost the original cluster UID")
	}
	var keys memPrivate
	if err := json.Unmarshal(raw, &keys); err != nil {
		t.Fatal(err)
	}
	if proof, ok := tagsKey.get(t.Context(), keys); !ok || proof != proofFor(refreshSuccessToken, "") {
		t.Error("refresh lost the original create token proof")
	}
	if got := loadCreateRecord(t.Context(), keys, identityHeld); got != want {
		t.Errorf("create record after %s refresh = %+v, want %+v", lifecycle, got, want)
	}
}
