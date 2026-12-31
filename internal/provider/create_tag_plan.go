package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/securitygroup"
)

// A takeover with no resource tags keeps the existing tags as well as the
// configured defaults. The read after the takeover supplies that whole map.
func planTakeoverTagsAll(ctx context.Context, meta *Meta, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, seen seenCreate) {
	if !isCreatePlan(req, resp) {
		return
	}
	if !mayInheritTakeoverTags(ctx, meta, req, resp, seen) {
		return
	}
	var tags types.Map
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("tags"), &tags)...)
	if resp.Diagnostics.HasError() || !tags.IsNull() {
		return
	}
	at := path.Root(tagsAllAttribute)
	var planned types.Map
	resp.Diagnostics.Append(resp.Plan.GetAttribute(ctx, at, &planned)...)
	if resp.Diagnostics.HasError() || planned.IsUnknown() {
		return
	}
	// Keep the same plan if the lookup first sees the object during apply
	// and its tags contribute nothing beyond the configured defaults.
	if seen.live.found && !hasExtraTags(stringElements(planned), liveTakeoverTags(seen.live.object)) {
		return
	}
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, at, types.MapUnknown(types.StringType))...)
}

func mayInheritTakeoverTags(ctx context.Context, meta *Meta, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, seen seenCreate) bool {
	if seen.live.found {
		return seen.live.owner == "" && (seen.undecided || seen.key.proves(seen.key.id, seen.live) != "")
	}
	// Core can learn the target during apply. Leave room for the
	// live tags if the configuration can then prove a takeover.
	_, _, known := plannedTarget(ctx, meta, resp.Plan)
	return !known && mayTakeOver(ctx, req.Config, &resp.Diagnostics)
}

func liveTakeoverTags(object any) map[string]string {
	switch got := object.(type) {
	case *networkView:
		return tagAnswerOf(got.Tags).tags
	case *securitygroup.Group:
		return tagAnswerOfRequired(got.Tags).tags
	default:
		return nil
	}
}
