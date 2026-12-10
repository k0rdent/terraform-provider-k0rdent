package provider

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// The configured token on a cluster made before it was configured. Such a cluster
// carries a per-call token in its tag, which an adopt-only recovery would refuse
// as made elsewhere, so when the configuration sets the token and the tag
// differs, the plan shows an update that writes the configured token.
//
// The token is write-only, so the read keeps a digest of the platform's token in
// private state and the plan compares digests, and private state then holds no
// more of the token than state does.
//
// The read keeps the digest only for the UID the row holds once it is done. A row
// with none takes the first UID it reads (own_object.go), so no write is planned
// for a cluster made under the id since.

func tokenDigest(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// configuredCreateToken is the configured `create_token`, null when there is no
// configuration, as for a destroy.
func configuredCreateToken(ctx context.Context, config tfsdk.Config, diags *diag.Diagnostics) types.String {
	token := types.StringNull()
	if config.Schema != nil && !config.Raw.IsNull() {
		diags.Append(config.GetAttribute(ctx, path.Root(createTokenAttribute), &token)...)
	}
	return token
}

// tokenTagStale says the configuration sets a token that the held cluster's
// tag doesn't carry, as the last read of it found.
func (r createRecord) tokenTagStale(ctx context.Context, config tfsdk.Config) (string, bool) {
	// An unknown token reads as "", so it's never stale.
	token := configuredCreateToken(ctx, config, &diag.Diagnostics{}).ValueString()
	return token, token != "" && r.TagDigest != "" && r.TagDigest != tokenDigest(token)
}

// planCreateTokenTag plans the update that writes the configured token to the
// tag. `tags_all` goes unknown, since the write sends the tags again with it.
func planCreateTokenTag(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, record createRecord) {
	if _, stale := record.tokenTagStale(ctx, req.Config); !stale {
		return
	}
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(tagsAllAttribute), types.MapUnknown(types.StringType))...)
	// Local: decided from configuration and the last read's private state.
	resp.Diagnostics.AddWarning("The cluster's create token tag will be written",
		fmt.Sprintf("`create_token` is set, and the cluster's `%s` tag holds another token, as a cluster made "+
			"before the token was configured does. Applying writes the configured token to that tag on the "+
			"cluster with the UID state holds, so an adopt-only recovery with this token finds it. The tags "+
			"are sent with it, so `tags_all` shows as known after apply.", createTokenTag()))
}
