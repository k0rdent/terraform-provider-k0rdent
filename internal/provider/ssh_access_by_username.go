package provider

import (
	"context"
	"slices"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// A computed key reference changes the identity of a Terraform set element.
// Match users by username, keeping the planned membership and configured fields.
func plannedSSHAccess(ctx context.Context, plan tfsdk.Plan, state *tfsdk.State, diags *diag.Diagnostics) (tftypes.Value, error) {
	var want, got types.Set
	diags.Append(plan.GetAttribute(ctx, path.Root(nameSSHAccess), &want)...)
	diags.Append(state.GetAttribute(ctx, path.Root(nameSSHAccess), &got)...)
	var users, echo []sshUserModel
	diags.Append(want.ElementsAs(ctx, &users, false)...)
	if !got.IsNull() {
		diags.Append(got.ElementsAs(ctx, &echo, false)...)
	}
	byName := sshUsersByName(echo)
	for i, user := range users {
		read, found := byName[user.Username.ValueString()]
		if !found {
			read.Credentials = types.ListNull(types.StringType)
			read.SSHPublicKeys = types.ListNull(types.StringType)
		}
		if user.Credentials.IsUnknown() {
			users[i].Credentials = read.Credentials
		}
		if user.SSHPublicKeys.IsUnknown() {
			users[i].SSHPublicKeys = read.SSHPublicKeys
		}
		if user.Sudo.IsUnknown() {
			users[i].Sudo = read.Sudo
		}
		if user.DisplayName.IsUnknown() {
			users[i].DisplayName = read.DisplayName
		}
	}
	result, d := types.SetValueFrom(ctx, sshUserObjectType(), users)
	diags.Append(d...)
	return result.ToTerraformValue(ctx)
}

// UseStateForUnknown matches set elements by position, which swaps users.
type refsByUsername struct{ described }

var keepRefsByUsername = refsByUsername{"keys and references kept from state, by username"}

func (refsByUsername) PlanModifySet(ctx context.Context, req planmodifier.SetRequest, resp *planmodifier.SetResponse) {
	plan, state := resp.PlanValue, req.StateValue
	if plan.IsNull() || plan.IsUnknown() || state.IsUnknown() {
		return
	}
	var planned, held []sshUserModel
	if plan.ElementsAs(ctx, &planned, false).HasError() ||
		(!state.IsNull() && state.ElementsAs(ctx, &held, false).HasError()) {
		return
	}
	byName := sshUsersByName(held)
	var configured []sshUserModel
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() ||
		req.ConfigValue.ElementsAs(ctx, &configured, false).HasError() {
		return
	}
	leftOut := sshUsersByName(slices.DeleteFunc(configured, func(u sshUserModel) bool { return u.Username.IsUnknown() }))
	for i, u := range planned {
		if u.Username.IsUnknown() {
			continue
		}
		name := u.Username.ValueString()
		c, inConfig := leftOut[name]
		if !inConfig {
			continue
		}
		h, held := byName[name]
		planned[i] = retainOmittedUserFields(u, c, h, held, !req.State.Raw.IsNull())
	}
	out, d := types.SetValueFrom(ctx, sshUserObjectType(), planned)
	resp.Diagnostics.Append(d...)
	if !d.HasError() {
		resp.PlanValue = out
	}
}

func retainOmittedUserFields(planned, configured, held sshUserModel, hasHeld, managed bool) sshUserModel {
	if !hasHeld {
		held.Credentials = planned.Credentials
		held.SSHPublicKeys = types.ListNull(types.StringType)
	}
	planned.Credentials = inheritOmittedSSHList(planned.Credentials, configured.Credentials, held.Credentials)
	planned.SSHPublicKeys = inheritOmittedSSHList(planned.SSHPublicKeys, configured.SSHPublicKeys, held.SSHPublicKeys)
	// Core can carry forward the old value of an optional computed field.
	// A managed user still plans to clear fields removed from configuration.
	if managed {
		if configured.Sudo.IsNull() {
			planned.Sudo = types.StringNull()
		}
		if configured.DisplayName.IsNull() {
			planned.DisplayName = types.StringNull()
		}
	}
	return planned
}

func inheritOmittedSSHList(planned, configured, held types.List) types.List {
	if planned.IsUnknown() && configured.IsNull() {
		return held
	}
	return planned
}
