package recovery_test

import (
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/sdk/recovery"
)

func TestDeriveCreateID(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		scope, region, kind, token, want string
	}{
		{"demo", "us-texas-1", recovery.KindNetwork, "durable-test-token", "tf-8538d29c4c35d37a"},
		{"a", "bc", recovery.KindNetwork, "token", "tf-84371db8952021f3"},
		{"ab", "c", recovery.KindNetwork, "token", "tf-59facf2569a08716"},
	} {
		if got := recovery.DeriveCreateID(tc.scope, tc.region, tc.kind, tc.token); got != tc.want {
			t.Errorf("derive for scope %q and region %q: got %q, want %q", tc.scope, tc.region, got, tc.want)
		}
	}
}

// An ID proves nothing on its own, derived or not: anyone who can create in the
// scope can create under it. Only the create token proves ownership.
func TestCreateOrAdoptChecksUntaggedProof(t *testing.T) {
	t.Parallel()
	untagged := recovery.CreateIdentity{ID: "tf-8538d29c4c35d37a", UID: "platform-uid"}
	if key := (recovery.CreateKey{ID: untagged.ID}); key.Owns(untagged) || key.MatchesProof(untagged) {
		t.Error("an ID without a create token proved ownership of the untagged object")
	}
	key := recovery.CreateKey{ID: untagged.ID, Token: "durable-test-token"}
	if !key.Owns(recovery.CreateIdentity{ID: untagged.ID, UID: untagged.UID, Token: key.Token}) {
		t.Error("the matching create token did not prove ownership")
	}
	for _, got := range []recovery.CreateIdentity{untagged, {ID: "other-id", UID: untagged.UID, Token: key.Token},
		{ID: untagged.ID, Token: key.Token}, {ID: untagged.ID, UID: untagged.UID, Token: "platform-tag"}} {
		if key.Owns(got) {
			t.Errorf("the key unexpectedly proved ownership of %+v", got)
		}
	}
}
