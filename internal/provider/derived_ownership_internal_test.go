package provider

import (
	"strings"
	"testing"

	sdk "github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/sdk/recovery"
)

// A derived ID without a create token doesn't prove the SDK may adopt the
// object under it. Only the import path's diagnostics still name it.
func TestADerivedIDWithoutATokenOwnsNothing(t *testing.T) {
	const id = "tf-8538d29c4c35d37a"
	key := createKey{id: id, derived: true}
	untagged := sdk.CreateIdentity{ID: id, UID: heldDeleteUID}
	if key.sdkKey().Owns(untagged) || key.sdkKey().MatchesProof(untagged) {
		t.Error("the SDK adopted an untagged object on its derived ID alone")
	}

	importOnly := convergingCreate{kind: "file store", key: key, requireImport: true}
	if proof, cannot := importOnly.provenance(id, createLookup{found: true, uid: heldDeleteUID}); cannot != "" ||
		!strings.Contains(proof, "derived from the configured create token") {
		t.Errorf("import-only provenance = %q, %q, want the derived ID named", proof, cannot)
	}
	if proof := importOnly.proof(id, createLookup{found: true, uid: heldDeleteUID}); proof != "" {
		t.Errorf("import-only proof = %q, want none", proof)
	}
	adoptable := convergingCreate{kind: "file store", key: key}
	if proof, cannot := adoptable.provenance(id, createLookup{found: true, uid: heldDeleteUID}); proof != "" || cannot == "" {
		t.Errorf("provenance outside the import path = %q, %q, want no proof", proof, cannot)
	}
}
