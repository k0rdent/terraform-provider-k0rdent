package provider

import (
	"context"
	"slices"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// A changed merge must survive the wait so apply can send the edit.
// The second result tells callers whether the merge has resolved.
func resumeTagFields(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, keep ...string) ([]string, bool) {
	if req.State.Raw.IsNull() || resp.Plan.Raw.IsNull() || len(resp.RequiresReplace) != 0 {
		return keep, false
	}
	at := path.Root(tagsAllAttribute)
	var merged, prior types.Map
	resp.Diagnostics.Append(resp.Plan.GetAttribute(ctx, at, &merged)...)
	resp.Diagnostics.Append(req.State.GetAttribute(ctx, at, &prior)...)
	if resp.Diagnostics.HasError() || merged.IsNull() || !fullyKnown(merged) {
		return keep, false
	}
	if merged.Equal(prior) && !req.Config.Raw.IsFullyKnown() {
		return keep, true
	}
	return append(slices.Clip(keep), tagsAllAttribute), true
}

func resumeTagsChanged(ctx context.Context, kind string, plan tfsdk.Plan, fresh tfsdk.State, diags *diag.Diagnostics) bool {
	switch kind {
	case nameNetwork, securityGroupKind, nameCluster:
		at := path.Root(tagsAllAttribute)
		var planned, actual types.Map
		diags.Append(plan.GetAttribute(ctx, at, &planned)...)
		diags.Append(fresh.GetAttribute(ctx, at, &actual)...)
		return !diags.HasError() && !planned.IsNull() && fullyKnown(planned) && !planned.Equal(actual)
	default:
		return false
	}
}
