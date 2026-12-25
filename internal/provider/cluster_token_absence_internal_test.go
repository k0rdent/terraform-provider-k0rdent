package provider

import (
	"bytes"
	"encoding/json"
	"maps"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestLegacyClusterRetagKeepsTheLiveCreateToken(t *testing.T) {
	const binding = "/v1/regions/test/compute/cluster-types/test"
	const token = "legacy-live-token"
	p := &keptPlatform{}
	p.reads = []func(map[string]any){func(body map[string]any) {
		body["tags"] = map[string]string{"owner": "team-a", createTokenTag(): token}
		if len(p.writes) == 1 {
			body["tags"] = preflightPatchTags(t, p.writes[0])
		}
	}}
	updatedTags := tfTags(map[string]string{"owner": "team-c"})
	r := newProtocolRun(t, p.server(t).URL, clusterResourceSuffix, map[string]tftypes.Value{
		"id": str("c1"), nameClusterType: str(binding), nameDisplayName: str("old"),
		nameNodePool: workersValue(1), "tags": updatedTags,
	}, map[string]string{"update": "5s"})
	prior := legacyPoolRow(t, r, binding, 1)
	prior = withValues(t, prior, map[string]tftypes.Value{"timeouts": recoveryValue(t, r.config, "timeouts")})
	state, proof := r.read(prior, legacyUID(t, identityHeld))
	checkClusterTokenProof(t, proof, tokenDigest(token))
	plan := r.plan(state, proof)
	if len(plan.replace) != 0 || plan.state.Equal(state) {
		t.Fatal("expected an in-place tag change")
	}
	if writes := p.sent(); len(writes) != 0 {
		t.Fatalf("refresh and plan sent %d writes, want zero", len(writes))
	}

	got := r.apply(t.Context(), state, plan)
	if errs := diagnosticErrors(got.diags); len(errs) != 0 || got.state.IsNull() {
		t.Fatalf("tag update failed: %v", errs)
	}
	writes := p.sent()
	if len(writes) != 1 {
		t.Fatalf("tag update sent %d writes, want one PATCH", len(writes))
	}
	want := map[string]string{"owner": "team-c", createTokenTag(): token}
	if sent := preflightPatchTags(t, writes[0]); !maps.Equal(sent, want) {
		t.Error("PATCH did not retain the live create token alongside the new owner tag")
	}
	checkIntentTags(t, got.state, updatedTags)
	checkClusterTokenProof(t, got.private, tokenDigest(token))
	assertPrivateOmitsCreateToken(t, token, plan.private, got.private)
}

func assertPrivateOmitsCreateToken(t *testing.T, token string, private ...[]byte) {
	t.Helper()
	for _, data := range private {
		var keys map[string][]byte
		if err := json.Unmarshal(data, &keys); err != nil {
			t.Fatal(err)
		}
		for key, value := range keys {
			if bytes.Contains(value, []byte(token)) {
				t.Errorf("private key %q contains the raw create token", key)
			}
		}
	}
}

func TestClusterTokenAppearsAfterRecordedAbsence(t *testing.T) {
	const binding = "/v1/regions/test/compute/cluster-types/test"
	const token = "new-owner"
	p := &keptPlatform{reads: []func(map[string]any){
		func(map[string]any) {},
		func(body map[string]any) {
			body["tags"] = map[string]string{createTokenTag(): token}
		},
	}}
	r := newProtocolRun(t, p.server(t).URL, clusterResourceSuffix, nil, map[string]string{"delete": "1s"})
	prior := legacyPoolRow(t, r, binding, 1)
	prior = withValues(t, prior, map[string]tftypes.Value{"timeouts": recoveryValue(t, r.config, "timeouts")})
	legacy := legacyUID(t, identityHeld)
	state, private := r.read(prior, legacy)
	absence := checkClusterTokenProof(t, private, "")

	// Both rows lack cluster_create, which could independently pin the token.
	// Only the second row remembers that the cluster had no token.
	var keys map[string][]byte
	if err := json.Unmarshal(legacy, &keys); err != nil {
		t.Fatal(err)
	}
	keys["ownership_digests"] = absence
	recorded, err := json.Marshal(keys)
	if err != nil {
		t.Fatal(err)
	}

	legacyState, learned := r.read(withoutTokenDigest(t, state), legacy)
	if legacyState.IsNull() {
		t.Fatal("refresh dropped the legacy cluster")
	}
	checkClusterTokenProof(t, learned, tokenDigest(token))

	fresh, saved := r.read(state, recorded)
	if !fresh.Equal(state) {
		t.Fatal("refresh changed the retained cluster")
	}
	checkClusterTokenProof(t, saved, "")
	got := r.destroy(fresh, saved)
	if writes := p.sent(); len(writes) != 0 {
		t.Errorf("expected no writes, got %v", writes)
	}
	containsAll(t, "destroy refusal", strings.Join(diagnosticErrors(got.diags), "\n"), "token changed")
	if !got.state.Equal(state) {
		t.Fatal("refused destroy changed the retained cluster")
	}
	checkClusterTokenProof(t, got.private, "")
}

func checkClusterTokenProof(t *testing.T, private []byte, wantDigest string) []byte {
	t.Helper()
	if protocolPrivateUID(t, private) != identityHeld {
		t.Fatal("lost the original cluster UID")
	}
	var keys map[string][]byte
	if err := json.Unmarshal(private, &keys); err != nil {
		t.Fatal(err)
	}
	raw := keys["ownership_digests"]
	var pair map[string]string
	if err := json.Unmarshal(raw, &pair); err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(pair, map[string]string{"Token": wantDigest, "Receipt": ""}) {
		t.Fatal("unexpected cluster token or receipt digest")
	}
	return raw
}
