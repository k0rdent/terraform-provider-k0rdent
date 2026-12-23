package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

type ruleCount struct{ described }

func (ruleCount) PlanModifyInt64(ctx context.Context, req planmodifier.Int64Request, resp *planmodifier.Int64Response) {
	if req.Plan.Raw.IsNull() || !req.PlanValue.IsUnknown() || req.ConfigValue.IsUnknown() {
		return
	}
	lists := []string{nameIngress, nameEgress}
	if !req.State.Raw.IsNull() {
		if !inputsChanged(ctx, req.Plan, req.State, lists, &resp.Diagnostics) {
			resp.PlanValue = req.StateValue
			return
		}
		if req.StateValue.IsNull() {
			return
		}
	}
	total := 0
	for _, name := range lists {
		var rules types.List
		resp.Diagnostics.Append(req.Plan.GetAttribute(ctx, path.Root(name), &rules)...)
		if resp.Diagnostics.HasError() || rules.IsUnknown() {
			return
		}
		total += len(rules.Elements())
	}
	resp.PlanValue = types.Int64Value(int64(total))
}

type attachedGroups struct{ described }

func (attachedGroups) PlanModifyList(ctx context.Context, req planmodifier.ListRequest, resp *planmodifier.ListResponse) {
	if !recomputed(req.Plan, req.State, req.ConfigValue, req.PlanValue) {
		return
	}
	if !inputsChanged(ctx, req.Plan, req.State, []string{nameSecurityGroups}, &resp.Diagnostics) {
		resp.PlanValue = req.StateValue
		return
	}
	var groups types.List
	resp.Diagnostics.Append(req.Plan.GetAttribute(ctx, path.Root(nameSecurityGroups), &groups)...)
	if resp.Diagnostics.HasError() || groups.IsNull() || groups.IsUnknown() || len(groups.Elements()) == 0 {
		return
	}
	for _, g := range groups.Elements() {
		if g.IsUnknown() {
			return
		}
	}
	resp.PlanValue = groups
}

type keptGrantStatus struct {
	described
	settledBy stateTable
}

func (g keptGrantStatus) PlanModifyMap(ctx context.Context, req planmodifier.MapRequest, resp *planmodifier.MapResponse) {
	if !recomputed(req.Plan, req.State, req.ConfigValue, req.PlanValue) {
		return
	}
	if !settledBefore(ctx, g.settledBy, req.State, &resp.Diagnostics) ||
		inputsChanged(ctx, req.Plan, req.State, []string{nameConsumers, nameCapacityGiB}, &resp.Diagnostics) {
		return
	}
	var consumers types.Map
	resp.Diagnostics.Append(req.Plan.GetAttribute(ctx, path.Root(nameConsumers), &consumers)...)
	if resp.Diagnostics.HasError() {
		return
	}
	entries, statuses := consumers.Elements(), req.StateValue.Elements()
	if len(entries) != len(statuses) {
		return
	}
	for ref, status := range statuses {
		if !activeAddressGrant(status, entries[ref]) {
			return
		}
	}
	resp.PlanValue = req.StateValue
}

func activeAddressGrant(status, consumer attr.Value) bool {
	s, ok := status.(types.Object)
	if !ok || s.IsNull() || s.IsUnknown() {
		return false
	}
	c, ok := consumer.(types.Object)
	if !ok || c.IsNull() || c.IsUnknown() {
		return false
	}
	state, okState := s.Attributes()[nameState].(types.String)
	reason, okReason := s.Attributes()[nameStateReason].(types.String)
	kind, okKind := c.Attributes()["type"].(types.String)
	if !okState || !okReason || !okKind {
		return false
	}
	return state.ValueString() == string(k0rdent.FileStoreConsumerStatusStateActive) && reason.IsNull() &&
		kind.ValueString() == string(k0rdent.ConsumerTypeIpAddress)
}
