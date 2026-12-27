package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

func (r createRecord) tokenTagStale(ctx context.Context, config tfsdk.Config) (string, bool) {
	token := configuredCreateToken(ctx, config, &diag.Diagnostics{}).ValueString()
	return token, token != "" && r.TagDigest != "" && r.TagDigest != tokenDigest(token)
}

func planCreateTokenTag(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, record createRecord) {
	if _, stale := record.tokenTagStale(ctx, req.Config); !stale {
		return
	}
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(tagsAllAttribute), types.MapUnknown(types.StringType))...)
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(tokenDigestAttribute), types.StringUnknown())...)
	resp.Diagnostics.AddWarning("The cluster's create token tag will be written",
		fmt.Sprintf("`create_token` is set, and the cluster's `%s` tag holds another token, as a cluster made "+
			"before the token was configured does. Applying writes the configured token to that tag on the "+
			"cluster with the UID state holds, so an adopt-only recovery with this token finds it. The tags "+
			"are sent with it, so `tags_all` shows as known after apply.", createTokenTag()))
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
