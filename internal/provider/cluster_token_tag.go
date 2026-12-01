package provider

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// The configured token on a cluster made before it was configured.
//
// A cluster created without `create_token`, by a release before it or by a
// configuration that added it later, carries a per-call token in its tag. An
// adopt-only recovery with the configured token would refuse it as made
// elsewhere. So when the configuration sets the token and the platform's tag
// differs, the plan shows an update and the apply writes the configured
// token to the tag, as a create under the token would have.
//
// The token is write-only, so a read can't put it in state for the plan to
// compare. The read keeps a digest of the platform's token in private state
// instead, and the plan compares the configured token's digest with it. A
// digest, not the token, so private state holds no more of it than state
// does.
//
// The read keeps the digest only for the UID the row holds once the read is
// done. A row with none takes the first UID it reads, as own_object.go says,
// and a cluster made under the id since drops the row, so no write is
// planned for it. The write goes through the update's read of the held UID,
// so a cluster made under the id after the plan is refused before anything
// is sent.

// tokenTagKey is the private state key for the digest of the token the
// platform's tag held at the last read of the held UID.
const tokenTagKey = "create_token_tag"

func tokenDigest(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// recordTokenTag keeps the digest of token, the tag a read found, when uid
// is the UID the row holds, and forgets any digest otherwise.
func recordTokenTag(ctx context.Context, private privateWriter, held, uid, token string) diag.Diagnostics {
	if v := reflect.ValueOf(private); !v.IsValid() || (v.Kind() == reflect.Pointer && v.IsNil()) {
		return nil
	}
	if held == "" || uid != held {
		return private.SetKey(ctx, tokenTagKey, nil)
	}
	raw, err := json.Marshal(tokenDigest(token))
	if err != nil {
		return nil
	}
	return private.SetKey(ctx, tokenTagKey, raw)
}

// heldTokenTag is the digest recordTokenTag kept, and whether there is one.
func heldTokenTag(ctx context.Context, private privateState) (string, bool) {
	if v := reflect.ValueOf(private); !v.IsValid() || (v.Kind() == reflect.Pointer && v.IsNil()) {
		return "", false
	}
	raw, diags := private.GetKey(ctx, tokenTagKey)
	var digest string
	if diags.HasError() || len(raw) == 0 || json.Unmarshal(raw, &digest) != nil || digest == "" {
		return "", false
	}
	return digest, true
}

// configuredCreateToken is the configuration's `create_token`, or "" when
// it sets none or isn't known yet.
func configuredCreateToken(ctx context.Context, config tfsdk.Config) string {
	if config.Schema == nil || config.Raw.IsNull() {
		return ""
	}
	var token types.String
	if config.GetAttribute(ctx, path.Root(createTokenAttribute), &token).HasError() || token.IsNull() || token.IsUnknown() {
		return ""
	}
	return token.ValueString()
}

// tokenTagStale says the configuration sets a token that the held cluster's
// tag doesn't carry, as the last read of it found.
func tokenTagStale(ctx context.Context, config tfsdk.Config, private privateState) (string, bool) {
	token := configuredCreateToken(ctx, config)
	if token == "" || heldUID(ctx, private) == "" {
		return "", false
	}
	digest, ok := heldTokenTag(ctx, private)
	return token, ok && digest != tokenDigest(token)
}

// planCreateTokenTag plans the update that writes the configured token to
// the tag. `tags_all` goes unknown, since the write sends the tags again
// with it. The other tags stay as the configuration has them.
func planCreateTokenTag(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.State.Raw.IsNull() || resp.Plan.Raw.IsNull() {
		return
	}
	if _, stale := tokenTagStale(ctx, req.Config, req.Private); !stale {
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
