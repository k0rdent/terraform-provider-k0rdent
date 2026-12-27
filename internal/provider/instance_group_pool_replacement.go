package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/mapplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// The resource checks live pool membership before it can plan an in-place release.
type instanceGroupPoolPlan struct{ planmodifier.Map }

func (instanceGroupPoolPlan) documentsReplacement() bool { return true }

func (instanceGroupPoolPlan) Description(context.Context) string {
	return "replaced when a pool shrinks without named instances, and scaled in place when a pool grows"
}

func (p instanceGroupPoolPlan) MarkdownDescription(ctx context.Context) string {
	return p.Description(ctx)
}

func (r *instanceGroupResource) planRetainedPoolReplacement(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	pools := path.Root(nameNodePool)
	var config, prior types.Map
	if req.Config.GetAttribute(ctx, pools, &config).HasError() || req.State.GetAttribute(ctx, pools, &prior).HasError() {
		return
	}
	var replacement mapplanmodifier.RequiresReplaceIfFuncResponse
	instanceGroupPoolsRequireReplace(ctx, planmodifier.MapRequest{ConfigValue: config, StateValue: prior}, &replacement)
	resp.Diagnostics.Append(replacement.Diagnostics...)
	if replacement.RequiresReplace {
		resp.RequiresReplace.Append(path.Root(nameNodePool))
	}
}

func instanceGroupPoolsRequireReplace(ctx context.Context, req planmodifier.MapRequest, resp *mapplanmodifier.RequiresReplaceIfFuncResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return // the platform's counts are being adopted, not changed
	}

	have := instanceGroupPoolsFrom(ctx, req.StateValue, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}

	want := req.ConfigValue.Elements()
	for id, pool := range want {
		current, known := have[id]
		if !known {
			continue
		}
		if size, ok := poolSize(pool); ok && size < current {
			resp.RequiresReplace = true
			return
		}
	}
}

func poolSize(pool attr.Value) (int64, bool) {
	obj, ok := pool.(types.Object)
	if !ok || obj.IsNull() || obj.IsUnknown() {
		return 0, false
	}
	size, ok := obj.Attributes()["size"].(types.Int64)
	if !ok || size.IsNull() || size.IsUnknown() {
		return 0, false
	}
	return size.ValueInt64(), true
}
