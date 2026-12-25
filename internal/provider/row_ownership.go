package provider

import (
	"cmp"
	"context"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

const (
	receiptDigestAttribute = "create_receipt_digest"
	tokenDigestAttribute   = "create_token_digest"
)

// recordTokenDigest copies the token digest from private data into the row. An
// object known to have no token gets the digest of an empty one. Null means
// nothing was recorded, so a delete binds the token it reads, as v0.1.0 rows do.
func recordTokenDigest(ctx context.Context, private privateState, state *tfsdk.State, diags *diag.Diagnostics) {
	if state.Raw.IsNull() || state.Schema.GetAttributes()[tokenDigestAttribute] == nil {
		return
	}
	proof, recorded := tagsKey.get(ctx, private)
	if !recorded {
		return
	}
	diags.Append(state.SetAttribute(ctx, path.Root(tokenDigestAttribute), cmp.Or(proof.Token, tokenDigest("")))...)
}

// Terraform plans the replacement of a tainted object with no prior private
// data, so Delete gets the attributes alone. recordOwnership copies what
// private data proves into them, and restoreUID puts the UID back.
func recordOwnership(ctx context.Context, private privateState, state *tfsdk.State, diags *diag.Diagnostics) {
	if state.Raw.IsNull() {
		return
	}
	attributes := state.Schema.GetAttributes()
	if uid := heldUID(ctx, private); uid != "" && attributes["uid"] != nil {
		diags.Append(state.SetAttribute(ctx, path.Root("uid"), uid)...)
	}
	recordTokenDigest(ctx, private, state, diags)
	if attributes[receiptDigestAttribute] == nil {
		return
	}
	proof, _ := tagsKey.get(ctx, private)
	receipt, _ := ownershipReceiptKey.get(ctx, private)
	if digest := cmp.Or(proof.Receipt, receiptDigest(receipt)); digest != "" {
		diags.Append(state.SetAttribute(ctx, path.Root(receiptDigestAttribute), digest)...)
	}
}

// A failed update leaves the prior row as it was. The state it did record can
// still have lost the token digest, which private data keeps.
func recordUpdatedOwnership(ctx context.Context, resp *resource.UpdateResponse) {
	recordTokenDigest(ctx, resp.Private, &resp.State, &resp.Diagnostics)
	if !resp.Diagnostics.HasError() {
		recordOwnership(ctx, resp.Private, &resp.State, &resp.Diagnostics)
	}
}

func restoreUID(ctx context.Context, uid string, privates ...privateReadWriter) diag.Diagnostics {
	var diags diag.Diagnostics
	for _, private := range privates {
		if heldUID(ctx, private) == "" {
			diags.Append(recordUID(ctx, private, uid)...)
		}
	}
	return diags
}

func knownOrNull(v types.String) types.String {
	if v.IsUnknown() {
		return types.StringNull()
	}
	return v
}
