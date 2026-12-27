package provider

import (
	"strings"
	"testing"

	sdk "github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/sdk/recovery"
)

// The SDK never adopts on a derived ID alone. The provider does so only for a
// kind without tags, which can't show the token itself, and only under exactly
// that ID.
func TestADerivedIDAloneProvesOnlyAKindWithoutTags(t *testing.T) {
	const id = "tf-8538d29c4c35d37a"
	untagged := createKey{id: id, derived: true, durableToken: true}
	found := createLookup{found: true, uid: heldDeleteUID}
	identity := sdk.CreateIdentity{ID: id, UID: heldDeleteUID}
	if untagged.sdkKey().Owns(identity) || untagged.sdkKey().MatchesProof(identity) {
		t.Error("the SDK adopted an untagged object on its derived ID alone")
	}
	if proof, cannot := (convergingCreate{kind: fileStoreKind, key: untagged}).provenance(id, found); cannot != "" ||
		!strings.Contains(proof, "derived from the configured create token") {
		t.Errorf("provenance without tags = %q, %q, want the derived ID named", proof, cannot)
	}
	tagged := createKey{id: id, derived: true, token: "run-1", durableToken: true}
	for name, c := range map[string]struct {
		key    createKey
		id     string
		lookup createLookup
	}{
		"a kind with tags":       {tagged, id, found},
		"another ID":             {untagged, "tf-0123456789abcdef", found},
		"an ID that was set":     {createKey{id: id}, id, found},
		"an object with a token": {untagged, id, createLookup{found: true, uid: heldDeleteUID, token: "run-2"}},
	} {
		if proof, cannot := (convergingCreate{kind: fileStoreKind, key: c.key}).provenance(c.id, c.lookup); proof != "" || cannot == "" {
			t.Errorf("%s: provenance = %q, %q, want no proof", name, proof, cannot)
		}
	}
}
