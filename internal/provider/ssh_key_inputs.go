package provider

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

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
		report = func(at path.Path, summary, detail string) {
			diags.AddAttributeError(at, summary, detail+"\n\n"+destroyRefreshFalse)
		}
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
