package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/instancegroup"
)

func missingSSHAccessAdvice(access types.Set, last *instancegroup.Group) string {
	if !failedWithInvalidConfiguration(last) {
		return ""
	}
	if access.IsUnknown() || (!access.IsNull() && len(access.Elements()) > 0) {
		return ""
	}
	return "This group has no `ssh_access`, a common cause of this failure. Add a user and key, " +
		"then apply again, which replaces the group."
}

func failedWithInvalidConfiguration(g *instancegroup.Group) bool {
	failed := g != nil && g.State != nil && *g.State == k0rdent.InstanceGroupStateFailed
	return failed && g.StateReason != nil && *g.StateReason == k0rdent.StateReasonINVALIDCONFIGURATION
}

func sshUsersByName(users []sshUserModel) map[string]sshUserModel {
	byName := make(map[string]sshUserModel, len(users))
	for _, user := range users {
		byName[user.Username.ValueString()] = user
	}
	return byName
}

func sshAccessRequest(ctx context.Context, v types.Set, writeOnly map[string][]string) (*[]k0rdent.SshUser, diag.Diagnostics) {
	var diags diag.Diagnostics
	if v.IsNull() || v.IsUnknown() {
		return nil, diags
	}
	var users []sshUserModel
	diags.Append(v.ElementsAs(ctx, &users, false)...)
	if diags.HasError() {
		return nil, diags
	}
	out := make([]k0rdent.SshUser, 0, len(users))
	for _, u := range users {
		user := k0rdent.SshUser{
			Username:    u.Username.ValueString(),
			Sudo:        optionalString(u.Sudo),
			DisplayName: optionalString(u.DisplayName),
		}
		switch keys, ok := writeOnly[u.Username.ValueString()]; {
		case ok:
			user.SshPublicKeys = &keys
		case !u.SSHPublicKeys.IsNull() && !u.SSHPublicKeys.IsUnknown():
			keys := []string{}
			diags.Append(u.SSHPublicKeys.ElementsAs(ctx, &keys, false)...)
			user.SshPublicKeys = &keys
		case !u.Credentials.IsNull() && !u.Credentials.IsUnknown():
			refs := []string{}
			diags.Append(u.Credentials.ElementsAs(ctx, &refs, false)...)
			user.SshPublicKeyCredentials = &refs
		}
		out = append(out, user)
	}
	return &out, diags
}

func sshAccessValue(ctx context.Context, echo *[]k0rdent.SshUser) (types.Set, diag.Diagnostics) {
	return sshAccessValueOver(ctx, echo, nil)
}

func sshAccessValueOver(ctx context.Context, echo *[]k0rdent.SshUser, priorKeys map[string]types.List) (types.Set, diag.Diagnostics) {
	var diags diag.Diagnostics
	if echo == nil || len(*echo) == 0 {
		return types.SetNull(sshUserObjectType()), diags
	}
	users := make([]sshUserModel, 0, len(*echo))
	for _, u := range *echo {
		keys, d := stringListOrNull(ctx, presentList(derefOrNil(u.SshPublicKeys)))
		diags.Append(d...)
		// An echo of references without keys says nothing about the keys.
		if prior, ok := priorKeys[u.Username]; ok && keys.IsNull() {
			keys = prior
		}
		refs, d := stringListOrNull(ctx, presentList(derefOrNil(u.SshPublicKeyCredentials)))
		diags.Append(d...)
		users = append(users, sshUserModel{
			Username:      types.StringValue(u.Username),
			SSHPublicKeys: keys,
			Credentials:   refs,
			Sudo:          stringOrNull(u.Sudo),
			DisplayName:   stringOrNull(u.DisplayName),
		})
	}
	set, d := types.SetValueFrom(ctx, sshUserObjectType(), users)
	diags.Append(d...)
	return set, diags
}

func sshAccessState(ctx context.Context, echo *[]k0rdent.SshUser, prior types.Set) (types.Set, diag.Diagnostics) {
	priorKnown := !prior.IsNull() && !prior.IsUnknown()
	switch {
	// An API that doesn't echo the field says nothing about it.
	case echo == nil && priorKnown:
		return prior, nil
	case echo != nil && len(*echo) == 0 && priorKnown && len(prior.Elements()) == 0:
		return prior, nil
	}
	var priorKeys map[string]types.List
	if priorKnown {
		var users []sshUserModel
		if d := prior.ElementsAs(ctx, &users, false); !d.HasError() {
			priorKeys = make(map[string]types.List, len(users))
			for _, u := range users {
				if !u.SSHPublicKeys.IsNull() && !u.SSHPublicKeys.IsUnknown() {
					priorKeys[u.Username.ValueString()] = u.SSHPublicKeys
				}
			}
		}
	}
	return sshAccessValueOver(ctx, echo, priorKeys)
}

func sshAccessWithoutUnknownCredentials(ctx context.Context, v types.Set, diags *diag.Diagnostics) types.Set {
	if v.IsNull() || v.IsUnknown() {
		return v
	}
	var users []sshUserModel
	diags.Append(v.ElementsAs(ctx, &users, false)...)
	for i := range users {
		if users[i].Credentials.IsUnknown() {
			users[i].Credentials = types.ListNull(types.StringType)
		}
	}
	out, d := types.SetValueFrom(ctx, sshUserObjectType(), users)
	diags.Append(d...)
	return out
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
