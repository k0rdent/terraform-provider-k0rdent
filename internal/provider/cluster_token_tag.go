package provider

import (
	"cmp"
	"context"
	"errors"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

// replacementToken checks the token separately from the UID. Its configured
// digest is available even when Terraform replaces a tainted row and drops
// the old private data. A refresh's tag digest alone can't authorize a delete.
type replacementToken struct {
	checkTag, setAside                bool
	configured, owned, sent, observed string
	conflict                          *string
}

func (t replacementToken) check(c cluster.Observation) error {
	if !t.checkTag {
		return nil
	}
	token := createTokenOf(&c.Tags)
	digest := tokenDigest(token)
	if token == "" || digest == t.configured || digest == t.owned || digest == t.sent {
		return nil
	}
	// Older rows can still replace clusters with a generated token. If they
	// already recorded a tag, a different tag invalidates that fallback.
	if t.owned == "" && (t.observed == "" || digest == t.observed) && madeUpTokenBy(token) != "" {
		return nil
	}
	if t.setAside {
		if t.conflict != nil {
			*t.conflict = digest
		}
		return errDeposedReplacementTokenChanged
	}
	return errReplacementTokenChanged
}

var errReplacementTokenChanged = errors.New("the cluster carries another create token. Another deployment may manage it. " +
	"The provider refused the delete, and the row stays in state. If you verified that this configuration should replace the cluster, " +
	"set `allow_replace = true` on the resource. Run `terraform apply` for a tainted row or " + shellCommands("terraform apply -replace='<address>'") + " for a forced replacement. " +
	"Review the new plan before approving it and remove `allow_replace` after the replacement. " +
	"To leave the cluster with another deployment, remove this resource's block or its `for_each` key, " +
	"then run " + removeRowCommand + ". Use the resource address shown in the plan. Make a new plan before applying")

var errDeposedReplacementTokenChanged = errors.New("the old cluster carries another create token. Another deployment may manage it. " +
	"The provider refused to delete the old cluster and kept its row. Later applies also check its token. " + deposedTokenAdvice)

var deposedTokenAdvice = "Use the resource address shown in the plan. Run " + removeRowCommand + " to remove both rows without deleting either cluster. " +
	"If the replacement still exists, run " + shellCommands("terraform import '<address>' '<replacement-id>'") + " to manage it again. Use the replacement's documented import ID. " +
	"To delete the old cluster, import it at a separate address after verifying its UID and ownership. Add a resource block for it there and run " +
	shellCommands("terraform import '<old address>' '<old-id>'") + " with the old cluster's documented import ID. " +
	"Then run " + shellCommands("terraform plan -destroy -target='<old address>'") + " and review it before running " + shellCommands("terraform destroy -target='<old address>'") + ". " +
	"Remove the temporary resource block after the targeted destroy"

func reportReplacementTokenRefusal(diags *diag.Diagnostics, err error) bool {
	if !errors.Is(err, errReplacementTokenChanged) && !errors.Is(err, errDeposedReplacementTokenChanged) {
		return false
	}
	addWaitError(diags, "Cannot replace the cluster", err)
	return true
}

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

// planStaleToken reports whether it marked the digest unknown. It does so if
// the configured token's digest differs from a recorded digest or the token
// won't be known until apply.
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
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(ownedTokenDigestAttribute), types.StringUnknown())...)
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

// warnOnAnothersToken warns when a delete or replacement plan sees a token
// this state didn't write. A replacement plan also knows the configured token,
// which a killed run of the same configuration may have written.
func warnOnAnothersToken(ctx context.Context, req resource.ModifyPlanRequest, record createRecord, deposed bool, diags *diag.Diagnostics) bool {
	if !record.carriesAnother() {
		return false
	}
	if !req.Plan.Raw.IsNull() {
		if token, stale := record.tokenTagStale(ctx, req.Config); token != "" && !stale {
			return false
		}
	}
	var id types.String
	if req.State.GetAttribute(ctx, path.Root("id"), &id).HasError() {
		return false
	}
	advice := fmt.Sprintf("To keep the cluster, don't apply this plan. Instead, take its block or its `for_each` key out of the configuration and run "+
		removeRowCommand+", %s. That only removes the row from this state, and sends nothing.", addressHint(ResourceName(clusterResourceSuffix)))
	if deposed {
		advice = deposedTokenAdvice + "."
	}
	diags.AddWarning("The cluster carries a create token this state didn't write",
		redactDiagnosticText(fmt.Sprintf("The `%s` tag of cluster %q, UID %s, no longer holds the token this state wrote. Another deployment "+
			"may have imported the cluster or taken it over. The token can also come from an edit of the tag, or from a run of "+
			"this configuration that was killed or whose state wasn't saved. Deleting the cluster affects every deployment that uses it.\n\n%s",
			createTokenTag(), id.ValueString(), record.UID, advice)))
	return true
}

// The token and UID are the same whether a second state took over the cluster
// or a runner recovered it after a lost state. A tag digest alone can't tell a
// configured token from a random one, so older rows can still be ambiguous.
func warnOnClusterTokenDeletion(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, deposed bool) {
	if resp.Diagnostics.HasError() || req.State.Raw.IsNull() || (!req.Plan.Raw.IsNull() && !replacesCluster(ctx, req, resp)) {
		return
	}
	record := loadCreateRecord(ctx, req.Private, heldUID(ctx, req.Private))
	warning := record
	if deposed {
		warning = record.withDeletionTokens(ctx, req.State)
	}
	if warnOnAnothersToken(ctx, req, warning, deposed, &resp.Diagnostics) {
		return
	}
	if record.Tokenless && !record.TokenSent && record.OwnDigest == "" && record.SentDigest == "" {
		return
	}
	resp.Diagnostics.AddWarning("This plan can delete a cluster shared by two states",
		"If another Terraform or OpenTofu state manages this cluster with the same `create_token`, applying this plan deletes the cluster for both states.")
}

func (r createRecord) withDeletionTokens(ctx context.Context, state tfsdk.State) createRecord {
	var uid, observed types.String
	var owned ownershipDigestValue
	if state.GetAttribute(ctx, path.Root("uid"), &uid).HasError() ||
		state.GetAttribute(ctx, path.Root(ownedTokenDigestAttribute), &owned).HasError() ||
		state.GetAttribute(ctx, path.Root(tokenDigestAttribute), &observed).HasError() {
		return r
	}
	r.UID = cmp.Or(r.UID, uid.ValueString())
	r.OwnDigest = cmp.Or(r.OwnDigest, owned.ValueString())
	r.TagDigest = cmp.Or(observed.ValueString(), r.TagDigest)
	return r
}

// recordTokenDigest copies the digest of the token the cluster holds from
// private data into the row. Null means no read or write has shown it, as in
// state from v0.1.0 before its first refresh.
func recordTokenDigest(ctx context.Context, private privateState, state *tfsdk.State, diags *diag.Diagnostics) {
	if state.Raw.IsNull() {
		return
	}
	record := loadCreateRecord(ctx, private, heldUID(ctx, private))
	if digest := record.TagDigest; digest != "" {
		diags.Append(state.SetAttribute(ctx, path.Root(tokenDigestAttribute), digest)...)
	}
	if record.OwnDigest != "" {
		diags.Append(state.SetAttribute(ctx, path.Root(ownedTokenDigestAttribute), record.OwnDigest)...)
	}
}
