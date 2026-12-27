package provider

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func holdKeysInState(ctx context.Context, private interface {
	privateState
	privateWriter
}, access types.Set) diag.Diagnostics {
	if absent(private) ||
		access.IsNull() || access.IsUnknown() {
		return nil
	}
	held := loadFingerprints(ctx, private)
	if held == nil {
		held = map[string][]string{}
	}
	var users []sshUserModel
	if access.ElementsAs(ctx, &users, false).HasError() {
		return nil
	}
	added := false
	for _, u := range users {
		name := u.Username.ValueString()
		var keys []string
		if _, ok := held[name]; ok || u.SSHPublicKeys.IsUnknown() || u.SSHPublicKeys.ElementsAs(ctx, &keys, false).HasError() || len(keys) == 0 {
			continue
		}
		held[name] = fingerprintList(keys)
		added = true
	}
	if !added {
		return nil
	}
	return saveFingerprints(ctx, private, held)
}

func sshPublicKeysWOAttribute() schema.MapAttribute {
	return schema.MapAttribute{
		Optional:    true,
		WriteOnly:   true,
		ElementType: types.ListType{ElemType: types.StringType},
		MarkdownDescription: "Public keys for the users in `ssh_access`, by username, sent on the create and never stored. " +
			"Requires Terraform 1.11 or OpenTofu 1.11 or later. For an import that plans no changes, use " +
			"this in place of the user's `ssh_public_keys`. The platform reports key references only. State " +
			"keeps them as `ssh_public_key_refs`. A changed key is found by its fingerprint and planned as " +
			"a change to `ssh_access`. After a create the provider checks against the keys it sent. After " +
			"an import it reads each key's fingerprint from the platform, which needs " +
			"`credentials.metadata.read` bound in the project. Without it, the plan warns and the apply " +
			"stops: it never plans no change over keys it can't check.",
	}
}

func sentKeys(users *[]k0rdent.SshUser) map[string][]string {
	out := map[string][]string{}
	if users == nil {
		return out
	}
	for _, u := range *users {
		if u.SshPublicKeys != nil {
			out[u.Username] = *u.SshPublicKeys
		}
	}
	return out
}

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

type sshAccessReader interface {
	GetAttribute(context.Context, path.Path, any) diag.Diagnostics
}

func sshAccessUsers(ctx context.Context, value sshAccessReader) []sshUserModel {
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
		if allUnknown || (configured && (wo == nil || !sameFingerprints(fingerprintList(wo), have))) ||
			(inline[user] != nil && !sameFingerprints(fingerprintList(inline[user]), have)) {
			changed = append(changed, user)
		}
	}
	slices.Sort(changed)
	return changed
}

func checkConfiguredKeys(ctx context.Context, req resource.ModifyPlanRequest, diags *diag.Diagnostics) {
	if req.Plan.Raw.IsNull() {
		return
	}
	var access types.Set
	var configured types.Map
	if req.Config.GetAttribute(ctx, path.Root(nameSSHAccess), &access).HasError() ||
		req.Config.GetAttribute(ctx, path.Root(nameSSHPublicKeysWO), &configured).HasError() ||
		access.IsUnknown() || configured.IsUnknown() {
		return
	}
	keys, _, d := writeOnlyKeys(ctx, configured)
	var users []sshUserModel
	if d.HasError() || (!access.IsNull() && access.ElementsAs(ctx, &users, false).HasError()) {
		return
	}
	creating := req.State.Raw.IsNull()
	report := diags.AddAttributeWarning
	if creating {
		report = diags.AddAttributeError
	}
	named, allKnown := checkNamedSSHUsers(users, keys, creating, report)
	if !allKnown {
		return
	}
	for _, user := range slices.Sorted(maps.Keys(keys)) {
		if !named[user] {
			report(path.Root(nameSSHPublicKeysWO), "Keys for a user `ssh_access` doesn't name",
				fmt.Sprintf("`ssh_public_keys_wo` has keys for %q, but `ssh_access` has no user of that name, so "+
					"the keys would go nowhere. Add the user to `ssh_access`, or correct the name.", user))
		}
	}
}

func checkNamedSSHUsers(users []sshUserModel, keys map[string][]string, creating bool,
	report func(path.Path, string, string),
) (map[string]bool, bool) {
	named, allKnown := map[string]bool{}, true
	for _, u := range users {
		if u.Username.IsUnknown() {
			allKnown = false
			continue
		}
		name := u.Username.ValueString()
		if named[name] {
			report(path.Root(nameSSHAccess), "An SSH user is written twice",
				fmt.Sprintf("`ssh_access` names %q more than once. Write each user once.", name))
		}
		named[name] = true
		wo, written := keys[name]
		checkSSHUserKeyInputs(name, u, wo, written, creating, report)
	}
	return named, allKnown
}

func checkSSHUserKeyInputs(name string, u sshUserModel, wo []string, written, creating bool,
	report func(path.Path, string, string),
) {
	inline := suppliedSSHList(u.SSHPublicKeys)
	refs := suppliedSSHList(u.Credentials)
	switch {
	case creating && !inline && !refs && (!written || (wo != nil && len(wo) == 0)):
		report(path.Root(nameSSHAccess), "An SSH user has no keys",
			fmt.Sprintf("`ssh_access` names %q with no keys, and the platform refuses a user without one. "+
				"Write the user's keys in `ssh_public_keys_wo`, as `%s = [...]`, or in the user's "+
				"`ssh_public_keys`, or give `ssh_public_key_refs`.", name, name))
	case inline && written:
		report(path.Root(nameSSHPublicKeysWO), "An SSH user's keys are written twice",
			fmt.Sprintf("%q has keys in both its `ssh_public_keys` and `ssh_public_keys_wo`. A create "+
				"sends only the write-only ones. Keep one of the two.", name))
	case (inline || written) && refs:
		report(path.Root(nameSSHAccess), "An SSH user has both keys and references",
			fmt.Sprintf("%q has keys and `ssh_public_key_refs`. A create sends one or the other, and "+
				"the platform makes new references from keys. Keep the keys, or the references.", name))
	}
}

func suppliedSSHList(value types.List) bool {
	return value.IsUnknown() || len(value.Elements()) > 0
}

func planNoUsersWhenLeftOut(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if !req.State.Raw.IsNull() || req.Plan.Raw.IsNull() {
		return
	}
	var configured types.Set
	if req.Config.GetAttribute(ctx, path.Root(nameSSHAccess), &configured).HasError() || !configured.IsNull() {
		return
	}
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(nameSSHAccess), types.SetNull(sshUserObjectType()))...)
}
