package provider

import (
	"cmp"
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// withRow takes the UID and the token digest from the row when private data has
// none, as after a second interrupt or a replacement that failed. The UID in
// the same row still has to match the cluster before anything is written. A row
// without a UID proves nothing.
func (r createRecord) withRow(uid, tokenDigest types.String) createRecord {
	if r.UID = cmp.Or(r.UID, uid.ValueString()); r.UID != "" {
		r.TagDigest = cmp.Or(r.TagDigest, tokenDigest.ValueString())
	}
	return r
}

func (r createRecord) tokenTagStale(ctx context.Context, config tfsdk.Config) (string, bool) {
	token := configuredCreateToken(ctx, config, &diag.Diagnostics{}).ValueString()
	return token, token != "" && r.TagDigest != "" && r.TagDigest != tokenDigest(token)
}

// planStaleToken plans a new token digest when state doesn't hold the
// configured token, and reports whether it did. A token that's only known at
// apply can turn out to be another one, so it plans a new digest too.
func planStaleToken(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) bool {
	var uid, digest types.String
	resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root("uid"), &uid)...)
	resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root(tokenDigestAttribute), &digest)...)
	record := loadCreateRecord(ctx, req.Private, heldUID(ctx, req.Private)).withRow(uid, digest)
	_, stale := record.tokenTagStale(ctx, req.Config)
	stale = stale || configuredCreateToken(ctx, req.Config, &resp.Diagnostics).IsUnknown()
	if stale {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(tokenDigestAttribute), types.StringUnknown())...)
	}
	return stale
}

func planCreateTokenTag(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if !planStaleToken(ctx, req, resp) {
		return
	}
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(tagsAllAttribute), types.MapUnknown(types.StringType))...)
	if configuredCreateToken(ctx, req.Config, &resp.Diagnostics).IsUnknown() {
		resp.Diagnostics.AddWarning("The cluster's create token tag may be written",
			fmt.Sprintf("The value of `create_token` is known only at apply. If it differs from the token in the cluster's "+
				"`%s` tag, applying writes it to that tag after every other change. So `tags_all` shows as known after apply.", createTokenTag()))
		return
	}
	resp.Diagnostics.AddWarning("The cluster's create token tag will be written",
		fmt.Sprintf("`create_token` is set, and the cluster's `%s` tag holds another token, as a cluster made "+
			"before the token was configured does. Applying writes the configured token to that tag on the "+
			"cluster with the UID state holds, after every other change, so an adopt-only recovery with this "+
			"token finds it. The tags are sent with it, so `tags_all` shows as known after apply.", createTokenTag()))
}

// recordTokenDigest copies the digest of the token the cluster holds from
// private data into the row. Null means no read or write has shown it, as in
// state from v0.1.0 before its first refresh.
func recordTokenDigest(ctx context.Context, private privateState, state *tfsdk.State, diags *diag.Diagnostics) {
	if state.Raw.IsNull() {
		return
	}
	if digest := loadCreateRecord(ctx, private, heldUID(ctx, private)).TagDigest; digest != "" {
		diags.Append(state.SetAttribute(ctx, path.Root(tokenDigestAttribute), digest)...)
	}
}
