package provider

import (
	"net/http"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestClusterClaimKeepsLivePoolMetadataAfterReceiptTransfer(t *testing.T) {
	const token = "operator-token"
	for _, tc := range []struct {
		name       string
		configured tftypes.Value
	}{
		{"known_token", str(token)},
		{"unknown_token", tftypes.NewValue(tftypes.String, tftypes.UnknownValue)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runPoolMetadataClaim(t, token, tc.configured)
		})
	}
}

func runPoolMetadataClaim(t *testing.T, token string, configured tftypes.Value) {
	t.Helper()
	platform, url := setupPoolMetadataClaim(t, token)
	k := pendingKinds()["cluster"]
	set := k.plan(t, k.build(&Meta{}))
	set[nameClusterType] = str(upgradeTypeRef)
	set[nameNodePool] = workersValue(1)
	set[createTokenAttribute] = configured
	run := newProtocolRun(t, url, clusterResourceSuffix, set, nil)
	null := tftypes.NewValue(run.obj, nil)
	plan := run.plan(null, nil)
	run.config = withValues(t, run.config, map[string]tftypes.Value{createTokenAttribute: str(token)})
	got := run.apply(t.Context(), null, plan)
	if errs := diagnosticErrors(got.diags); len(errs) > 0 || got.state.IsNull() {
		t.Fatalf("claim failed: %v", errs)
	}
	assertPoolClaimReceiptTransfer(t, platform)
	assertLegacyPoolState(t, got.state, got.private, verRef(1), 1, "training", false)
	assertWorkerMetadataUnknown(t, plan.state)
	conforms(t, plan.state, got.state)
}

func setupPoolMetadataClaim(t *testing.T, token string) (*slowPlatform, string) {
	t.Helper()
	platform := hardwarePlatform(t, "cluster")
	platform.body["uid"] = identityHeld
	platform.body["tags"] = map[string]string{createTokenTag(): token, derivedOwnershipTag: "original"}
	legacyPoolReply(verRef(1), 1, "training")(platform.body)
	platform.settle()
	mux := http.NewServeMux()
	mux.Handle("/", platform.handler())
	mux.HandleFunc("GET "+upgradeTypeRef, func(w http.ResponseWriter, req *http.Request) {
		poolMetadataCase{ref: upgradeTypeRef, source: map[string]any{"id": "workers"}}.serveCatalog(t, w, req)
	})
	server := claimAccessCase{}.server(t, mux)
	return platform, server.URL
}

func assertPoolClaimReceiptTransfer(t *testing.T, platform *slowPlatform) {
	t.Helper()
	if platform.sent(http.MethodPost, "/clusters") != 0 || platform.sent(http.MethodPatch, "/c1") != 1 {
		t.Fatal("expected a single receipt patch and no create")
	}
	platform.mu.Lock()
	tags, ok := platform.body["tags"].(map[string]any)
	receipt := ownershipReceipt(&tags)
	platform.mu.Unlock()
	if !ok || receipt == "" || receipt == "original" {
		t.Fatal("claim did not transfer the receipt")
	}
}

func assertWorkerMetadataUnknown(t *testing.T, state tftypes.Value) {
	t.Helper()
	workers := recoveryValue(t, recoveryValue(t, state, nameNodePool), "workers")
	for _, field := range []string{nameLabels, nameEffectiveTaints} {
		if recoveryValue(t, workers, field).IsKnown() {
			t.Errorf("plan fixed workers.%s before the claim", field)
		}
	}
}
