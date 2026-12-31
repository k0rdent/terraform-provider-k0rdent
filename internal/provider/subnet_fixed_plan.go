package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/resource/schema/boolplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

type subnetGatewayDefault struct{ described }

func (subnetGatewayDefault) PlanModifyBool(_ context.Context, req planmodifier.BoolRequest, resp *planmodifier.BoolResponse) {
	if !req.State.Raw.IsNull() && req.ConfigValue.IsNull() {
		resp.PlanValue = types.BoolValue(false)
	}
}

func replaceUnlessUnrecorded(ctx context.Context, req planmodifier.BoolRequest, resp *boolplanmodifier.RequiresReplaceIfFuncResponse) {
	resp.RequiresReplace = !req.StateValue.IsNull()
	if resp.RequiresReplace && req.ConfigValue.IsNull() && !req.Config.Raw.IsNull() && !replacementAllowed(ctx, req.Config) {
		resp.RequiresReplace = false
		warnFixedOmission(&resp.Diagnostics, req.Path, nameSubnet)
	}
}

func subnetMetadataRequiresReplace(ctx context.Context, req planmodifier.StringRequest, resp *stringplanmodifier.RequiresReplaceIfFuncResponse) {
	resp.RequiresReplace = true
	if req.ConfigValue.IsNull() && !req.Config.Raw.IsNull() && !replacementAllowed(ctx, req.Config) {
		resp.RequiresReplace = false
		warnFixedOmission(&resp.Diagnostics, req.Path, nameSubnet)
	}
}

type subnetMetadataDefault struct{ described }

func (subnetMetadataDefault) PlanModifyString(_ context.Context, req planmodifier.StringRequest, resp *planmodifier.StringResponse) {
	if !req.State.Raw.IsNull() && req.ConfigValue.IsNull() {
		resp.PlanValue = types.StringNull()
		if req.StateValue.Equal(types.StringValue("")) {
			resp.PlanValue = req.StateValue
		}
	}
}
