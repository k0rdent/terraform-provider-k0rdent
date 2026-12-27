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

func TestCreateOrAdoptChecksUntaggedProof(t *testing.T) {
	t.Parallel()
	identity := recovery.CreateIdentity{ID: "tf-8538d29c4c35d37a", UID: "platform-uid"}
	key := recovery.CreateKey{ID: identity.ID, Derived: true}
	if !key.Owns(identity) {
		t.Error("the derived ID did not prove ownership of the untagged object")
	}
	if (recovery.CreateKey{ID: identity.ID}).Owns(identity) {
		t.Error("a configured ID proved ownership without a derived ID or token")
	}
	for _, got := range []recovery.CreateIdentity{{ID: "other-id", UID: identity.UID}, {ID: identity.ID},
		{ID: identity.ID, UID: identity.UID, Token: "platform-tag"}} {
		if key.Owns(got) {
			t.Errorf("derived ID unexpectedly proved ownership of %+v", got)
		}
	}
}
