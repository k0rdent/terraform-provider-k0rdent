package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/objectplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
)

type networkTypeFromFabric struct{ described }

func (networkTypeFromFabric) PlanModifyString(ctx context.Context, req planmodifier.StringRequest, resp *planmodifier.StringResponse) {
	if set, unknown := fabricBlocksIn(ctx, req.Plan.GetAttribute, &resp.Diagnostics); len(set) == 1 && !unknown {
		resp.PlanValue = types.StringValue(set[0].kind)
	}
}

type managedEVPNDefaults struct{ described }

func (managedEVPNDefaults) PlanModifyObject(ctx context.Context, req planmodifier.ObjectRequest, resp *planmodifier.ObjectResponse) {
	const dhcp = "dhcp_enabled"
	if req.State.Raw.IsNull() || req.PlanValue.IsNull() || req.PlanValue.IsUnknown() {
		return
	}
	configured, ok := req.ConfigValue.Attributes()[dhcp]
	if !ok || !configured.IsNull() {
		return
	}
	fields := req.PlanValue.Attributes()
	fields[dhcp] = types.BoolValue(false)
	plan, ds := types.ObjectValue(req.PlanValue.AttributeTypes(ctx), fields)
	resp.Diagnostics.Append(ds...)
	resp.PlanValue = plan
}

// "auto" is satisfied by any allocated id, and a configured id by the same one reached through "auto".
func evpnRequiresReplace(ctx context.Context, req planmodifier.ObjectRequest, resp *objectplanmodifier.RequiresReplaceIfFuncResponse) {
	if fabricChanged(req) {
		resp.RequiresReplace = true
		return
	}
	var plan, state networkEVPNModel
	resp.Diagnostics.Append(req.PlanValue.As(ctx, &plan, basetypes.ObjectAsOptions{})...)
	resp.Diagnostics.Append(req.StateValue.As(ctx, &state, basetypes.ObjectAsOptions{})...)
	if resp.Diagnostics.HasError() {
		return
	}
	if v := plan.VlanID; !v.IsUnknown() && (v.ValueString() == "auto" || v.Equal(state.VlanIDResolved)) {
		plan.VlanID = state.VlanID
	}
	// v0.1.0 could record null when the API omitted the flag. Without
	// refresh, a plan can still normalize that state to false in place.
	if state.DHCPEnabled.IsNull() && plan.DHCPEnabled.Equal(types.BoolValue(false)) {
		plan.DHCPEnabled = state.DHCPEnabled
	}
	resp.RequiresReplace = !sameObject(ctx, plan, req, &resp.Diagnostics)
	if resp.RequiresReplace && omittedEVPNDHCP(ctx, req, plan, state) {
		plan.DHCPEnabled = state.DHCPEnabled
		resp.RequiresReplace = !sameObject(ctx, plan, req, &resp.Diagnostics)
		if !resp.RequiresReplace {
			warnFixedOmission(&resp.Diagnostics, req.Path.AtName("dhcp_enabled"), nameNetwork)
		}
	}
}

func omittedEVPNDHCP(ctx context.Context, req planmodifier.ObjectRequest, plan, state networkEVPNModel) bool {
	dhcp, ok := req.ConfigValue.Attributes()["dhcp_enabled"]
	return ok && dhcp.IsNull() && state.DHCPEnabled.ValueBool() && plan.DHCPEnabled.Equal(types.BoolValue(false)) &&
		!req.Config.Raw.IsNull() && !replacementAllowed(ctx, req.Config)
}

// An import records no pkey, so the first one configured is recorded rather than replaced.
func infinibandRequiresReplace(ctx context.Context, req planmodifier.ObjectRequest, resp *objectplanmodifier.RequiresReplaceIfFuncResponse) {
	if fabricChanged(req) {
		resp.RequiresReplace = true
		return
	}
	var plan, state networkIBModel
	resp.Diagnostics.Append(req.PlanValue.As(ctx, &plan, basetypes.ObjectAsOptions{})...)
	resp.Diagnostics.Append(req.StateValue.As(ctx, &state, basetypes.ObjectAsOptions{})...)
	if resp.Diagnostics.HasError() {
		return
	}
	if state.Pkey.IsNull() && hasKnownValue(state.PkeyAllocated) && hasKnownValue(plan.Pkey) {
		if !plan.Pkey.Equal(state.PkeyAllocated) {
			resp.Diagnostics.AddAttributeWarning(req.Path.AtName("pkey"),
				"Recording the configured `pkey` without replacing the network",
				fmt.Sprintf("The configuration says %s and the platform reports %s. The `nico` backend "+
					"ignores a requested PKey, so the provider cannot tell that from a network created with a "+
					"different one. If it really differs, replace the network with "+
					shellCommands("terraform apply -replace='<address>'")+". For a derived ID, choose a fresh `create_token` first.", plan.Pkey, state.PkeyAllocated))
		}
		plan.Pkey = state.Pkey
	}
	resp.RequiresReplace = !sameObject(ctx, plan, req, &resp.Diagnostics)
}

type autoKeepsAllocated struct{ described }

func (autoKeepsAllocated) PlanModifyString(_ context.Context, req planmodifier.StringRequest, resp *planmodifier.StringResponse) {
	if req.ConfigValue.ValueString() == "auto" && !req.StateValue.IsNull() && !req.StateValue.IsUnknown() {
		resp.PlanValue = req.StateValue
	}
}

type resolvedNetworkVLAN struct{ keepUnless }

func (m resolvedNetworkVLAN) PlanModifyString(ctx context.Context, req planmodifier.StringRequest, resp *planmodifier.StringResponse) {
	if !req.Plan.Raw.IsNull() && priorState(ctx, req.State) == creatingState {
		// The fabric can report a VLAN as soon as provisioning finishes.
		// Core can carry forward the prior null when the inputs are unchanged.
		resp.PlanValue = types.StringUnknown()
		return
	}
	m.keepUnless.PlanModifyString(ctx, req, resp)
}

type recordPkey struct{ described }

func (recordPkey) PlanModifyObject(ctx context.Context, req planmodifier.ObjectRequest, resp *planmodifier.ObjectResponse) {
	if req.StateValue.IsNull() || req.PlanValue.IsNull() || req.PlanValue.IsUnknown() || req.ConfigValue.IsNull() {
		return
	}
	var plan, state, config networkIBModel
	resp.Diagnostics.Append(req.PlanValue.As(ctx, &plan, basetypes.ObjectAsOptions{})...)
	resp.Diagnostics.Append(req.StateValue.As(ctx, &state, basetypes.ObjectAsOptions{})...)
	resp.Diagnostics.Append(req.ConfigValue.As(ctx, &config, basetypes.ObjectAsOptions{})...)
	if resp.Diagnostics.HasError() || !state.Pkey.IsNull() || !config.Pkey.IsNull() {
		return
	}
	plan.Pkey = state.PkeyAllocated
	obj, d := types.ObjectValueFrom(ctx, req.PlanValue.AttributeTypes(ctx), plan)
	resp.Diagnostics.Append(d...)
	resp.PlanValue = obj
}

func fabricChanged(req planmodifier.ObjectRequest) bool {
	return req.PlanValue.IsNull() || req.StateValue.IsNull() || req.PlanValue.IsUnknown()
}

// The block's modifiers run before its attributes' UseStateForUnknown, so an attribute the
// configuration leaves unset is still unknown here and counts as unchanged.
func sameObject(ctx context.Context, model any, req planmodifier.ObjectRequest, diags *diag.Diagnostics) bool {
	got, d := types.ObjectValueFrom(ctx, req.StateValue.AttributeTypes(ctx), model)
	diags.Append(d...)
	if diags.HasError() {
		return false
	}
	prior, config := req.StateValue.Attributes(), req.ConfigValue.Attributes()
	for name, v := range got.Attributes() {
		if v.IsUnknown() && config[name] != nil && config[name].IsNull() {
			continue
		}
		if !v.Equal(prior[name]) {
			return false
		}
	}
	return true
}
