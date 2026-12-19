package provider

import (
	"context"
	"slices"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

func replaceOnChangedKeys(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.State.Raw.IsNull() || req.Plan.Raw.IsNull() {
		return
	}
	var configured types.Map
	if req.Config.GetAttribute(ctx, path.Root(nameSSHPublicKeysWO), &configured).HasError() {
		return
	}
	keys, unknown, diags := writeOnlyKeys(ctx, configured)
	if diags.HasError() {
		return
	}
	if _, held := sshKeysBlockedKey.get(ctx, req.Private); held {
		resp.Diagnostics.Append(sshKeysBlockedKey.clear(ctx, resp.Private)...)
	}
	held := loadFingerprints(ctx, req.Private)
	text := usersWithConfiguredKeys(ctx, sshAccessUsers(ctx, req.Config))
	stateUsers := sshAccessUsers(ctx, req.State)
	inState := usersWithConfiguredKeys(ctx, stateUsers)
	referenced := usersWithReferences(stateUsers)
	unchecked := uncheckedSSHUsers(referenced, held, keys, text, inState, unknown)
	if len(unchecked) > 0 {
		planUncheckedKeys(ctx, resp, unchecked, loadUnchecked(ctx, req.Private))
		return
	}
	changed := changedSSHUsers(held, keys, text, unknown)
	warnRevokedKeys(&resp.Diagnostics, loadRevoked(ctx, req.Private))
	if len(changed) == 0 {
		return
	}
	// Terraform drops a replacement whose path planned no change.
	if markSSHReferencesUnknown(ctx, resp, changed) {
		resp.RequiresReplace = append(resp.RequiresReplace, path.Root(nameSSHAccess))
	}
}

func sshAccessUsers(ctx context.Context, value attributeGetter) []sshUserModel {
	var access types.Set
	var users []sshUserModel
	if value.GetAttribute(ctx, path.Root(nameSSHAccess), &access).HasError() || access.IsNull() ||
		access.IsUnknown() || access.ElementsAs(ctx, &users, false).HasError() {
		return nil
	}
	return users
}

func usersWithConfiguredKeys(ctx context.Context, users []sshUserModel) map[string][]string {
	out := map[string][]string{}
	for _, u := range users {
		if u.Username.IsUnknown() || u.SSHPublicKeys.IsNull() {
			continue
		}
		var ks []string
		if !keysUnknown(u.SSHPublicKeys) && (u.SSHPublicKeys.ElementsAs(ctx, &ks, false).HasError() || len(ks) == 0) {
			continue
		}
		out[u.Username.ValueString()] = ks
	}
	return out
}

func usersWithReferences(users []sshUserModel) map[string]bool {
	out := map[string]bool{}
	for _, u := range users {
		if !u.Credentials.IsNull() && !u.Credentials.IsUnknown() && len(u.Credentials.Elements()) > 0 {
			out[u.Username.ValueString()] = true
		}
	}
	return out
}

func uncheckedSSHUsers(referenced map[string]bool, held, writeOnly, inline, priorInline map[string][]string, allUnknown bool) []string {
	var unchecked []string
	for user := range referenced {
		if _, checked := held[user]; checked {
			continue
		}
		keys, configured := writeOnly[user]
		wantsWriteOnly := (configured && (keys == nil || len(keys) > 0)) || (allUnknown && !configured)
		_, wantsInline := inline[user]
		if wantsWriteOnly || (wantsInline && len(priorInline[user]) == 0) {
			unchecked = append(unchecked, user)
		}
	}
	return unchecked
}

func changedSSHUsers(held, writeOnly, inline map[string][]string, allUnknown bool) []string {
	var changed []string
	for user, have := range held {
		wo, configured := writeOnly[user]
		if allUnknown || writeOnlyKeysChanged(wo, configured, have) || inlineKeysChanged(inline[user], have) {
			changed = append(changed, user)
		}
	}
	slices.Sort(changed)
	return changed
}

// writeOnlyKeysChanged reports whether a configured write-only key list is
// unknown (nil) or fingerprints differently from the keys the cluster holds.
func writeOnlyKeysChanged(keys []string, configured bool, have []string) bool {
	if !configured {
		return false
	}
	return keys == nil || !sameFingerprints(fingerprintList(keys), have)
}

// inlineKeysChanged reports whether an inline key list is set and fingerprints
// differently from the keys the cluster holds.
func inlineKeysChanged(keys, have []string) bool {
	return keys != nil && !sameFingerprints(fingerprintList(keys), have)
}
