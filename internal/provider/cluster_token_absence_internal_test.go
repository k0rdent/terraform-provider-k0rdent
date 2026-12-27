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
	checkClusterToken(t, state, proof, token)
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
	checkClusterToken(t, got.state, got.private, token)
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

// A cluster without a create token can get one after the row recorded that it
// had none. The row follows it, and the cluster stays the row's by its UID.
func TestClusterTokenAppearsAfterRecordedAbsence(t *testing.T) {
	const binding = "/v1/regions/test/compute/cluster-types/test"
	const token = "added-later"
	p := &keptPlatform{reads: []func(map[string]any){
		func(map[string]any) {},
		func(body map[string]any) {
			body["tags"] = map[string]string{createTokenTag(): token}
		},
	}}
	r := newProtocolRun(t, p.server(t).URL, clusterResourceSuffix, nil, map[string]string{"delete": "1s"})
	prior := legacyPoolRow(t, r, binding, 1)
	prior = withValues(t, prior, map[string]tftypes.Value{"timeouts": recoveryValue(t, r.config, "timeouts")})
	state, private := r.read(prior, legacyUID(t, identityHeld))
	checkClusterToken(t, state, private, "")
	fresh, saved := r.read(state, private)
	checkClusterToken(t, fresh, saved, token)

	got := r.destroy(fresh, saved)
	writes := p.sent()
	if len(writes) != 1 || !strings.HasPrefix(writes[0], "DELETE "+identityPath) {
		t.Errorf("expected one delete of the row's cluster, got %v: %v", writes, diagnosticErrors(got.diags))
	}
}

// checkClusterToken checks the row's UID and the digest of the token that the
// last read or write showed.
func checkClusterToken(t *testing.T, state tftypes.Value, private []byte, token string) {
	t.Helper()
	if protocolPrivateUID(t, private) != identityHeld {
		t.Fatal("lost the original cluster UID")
	}
	if got := recoveryValue(t, state, tokenDigestAttribute); !got.Equal(str(tokenDigest(token))) {
		t.Fatalf("%s = %v, want the digest of the cluster's token", tokenDigestAttribute, got)
	}
}
