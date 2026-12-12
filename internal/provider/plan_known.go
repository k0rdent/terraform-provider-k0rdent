package provider

import (
	"context"
	"maps"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func inputsChanged(ctx context.Context, plan tfsdk.Plan, state tfsdk.State, inputs []string, diags *diag.Diagnostics) bool {
	for _, name := range inputs {
		var planned, prior attr.Value
		diags.Append(plan.GetAttribute(ctx, path.Root(name), &planned)...)
		diags.Append(state.GetAttribute(ctx, path.Root(name), &prior)...)
		if diags.HasError() || planned == nil || prior == nil {
			return true
		}
		if planned.IsUnknown() || !planned.Equal(prior) {
			return true
		}
	}
	return false
}

type keepUnless struct {
	inputs    []string
	nullOnly  bool
	settledBy *stateTable
}

// The attribute must move only with these inputs, and only through this resource's update.
func keepUnlessChanged(inputs ...string) keepUnless {
	return keepUnless{inputs: inputs}
}

func (k keepUnless) whileNull() keepUnless {
	k.nullOnly = true
	return k
}

func (k keepUnless) onceSettled(table stateTable) keepUnless {
	k.settledBy = &table
	return k
}

func (k keepUnless) Description(context.Context) string {
	s := "Keeps its value through an update"
	if k.nullOnly {
		s = "Stays null through an update"
	}
	if k.settledBy != nil {
		s += " once the resource has settled"
	}
	if len(k.inputs) > 0 {
		s += " unless `" + strings.Join(k.inputs, "`, `") + "` changes"
	}
	return s + "."
}

func (k keepUnless) MarkdownDescription(ctx context.Context) string { return k.Description(ctx) }

func (k keepUnless) keeps(ctx context.Context, plan tfsdk.Plan, state tfsdk.State, config, planned, prior attr.Value, diags *diag.Diagnostics) bool {
	if !recomputed(plan, state, config, planned) {
		return false
	}
	if k.nullOnly && !prior.IsNull() {
		return false
	}
	if k.settledBy != nil && !settledBefore(ctx, *k.settledBy, state, diags) {
		return false
	}
	return !inputsChanged(ctx, plan, state, k.inputs, diags)
}

func recomputed(plan tfsdk.Plan, state tfsdk.State, config, planned attr.Value) bool {
	return !state.Raw.IsNull() && !plan.Raw.IsNull() && planned.IsUnknown() && !config.IsUnknown()
}

func settledBefore(ctx context.Context, table stateTable, state tfsdk.State, diags *diag.Diagnostics) bool {
	var prior types.String
	diags.Append(state.GetAttribute(ctx, path.Root(nameState), &prior)...)
	return !diags.HasError() && !prior.IsNull() && !prior.IsUnknown() && table.settles(prior.ValueString())
}

func (k keepUnless) PlanModifyString(ctx context.Context, req planmodifier.StringRequest, resp *planmodifier.StringResponse) {
	if k.keeps(ctx, req.Plan, req.State, req.ConfigValue, req.PlanValue, req.StateValue, &resp.Diagnostics) {
		resp.PlanValue = req.StateValue
	}
}

func (k keepUnless) PlanModifyInt64(ctx context.Context, req planmodifier.Int64Request, resp *planmodifier.Int64Response) {
	if k.keeps(ctx, req.Plan, req.State, req.ConfigValue, req.PlanValue, req.StateValue, &resp.Diagnostics) {
		resp.PlanValue = req.StateValue
	}
}

func (k keepUnless) PlanModifyBool(ctx context.Context, req planmodifier.BoolRequest, resp *planmodifier.BoolResponse) {
	if k.keeps(ctx, req.Plan, req.State, req.ConfigValue, req.PlanValue, req.StateValue, &resp.Diagnostics) {
		resp.PlanValue = req.StateValue
	}
}

func (k keepUnless) PlanModifyList(ctx context.Context, req planmodifier.ListRequest, resp *planmodifier.ListResponse) {
	if k.keeps(ctx, req.Plan, req.State, req.ConfigValue, req.PlanValue, req.StateValue, &resp.Diagnostics) {
		resp.PlanValue = req.StateValue
	}
}

func (k keepUnless) PlanModifyMap(ctx context.Context, req planmodifier.MapRequest, resp *planmodifier.MapResponse) {
	if k.keeps(ctx, req.Plan, req.State, req.ConfigValue, req.PlanValue, req.StateValue, &resp.Diagnostics) {
		resp.PlanValue = req.StateValue
	}
}

func (k keepUnless) PlanModifyObject(ctx context.Context, req planmodifier.ObjectRequest, resp *planmodifier.ObjectResponse) {
	if k.keeps(ctx, req.Plan, req.State, req.ConfigValue, req.PlanValue, req.StateValue, &resp.Diagnostics) {
		resp.PlanValue = req.StateValue
	}
}

func (t stateTable) settles(state string) bool {
	switch t.states[state].verdict {
	case settled, settledOnceReady:
		return true
	}
	return false
}

// Only for a resource whose update ends in settledRead, which makes the planned state certain.
func planSettledState(ctx context.Context, table stateTable, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.State.Raw.IsNull() || req.Plan.Raw.IsNull() || sameButOptIn(resp.Plan.Raw, req.State.Raw) {
		return
	}
	var prior types.String
	resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root(nameState), &prior)...)
	if resp.Diagnostics.HasError() {
		return
	}
	planned := types.StringUnknown()
	if !prior.IsNull() && !prior.IsUnknown() && table.settles(prior.ValueString()) {
		planned = prior
	}
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(nameState), planned)...)
}

func settledRead[M any](ctx context.Context, planned types.String, table stateTable,
	read func(context.Context) (M, bool, diag.Diagnostics), stateOf func(M) types.String,
	wait func(context.Context) error) (M, bool, diag.Diagnostics, error) {
	for {
		m, found, diags := read(ctx)
		if diags.HasError() || !found || planned.IsUnknown() || planned.IsNull() {
			return m, found, diags, nil
		}
		got := stateOf(m)
		if got.IsNull() || got.IsUnknown() || got.Equal(planned) || table.settles(got.ValueString()) {
			return m, found, diags, nil
		}
		if err := wait(ctx); err != nil {
			return m, found, diags, err
		}
	}
}

type ruleCount struct{ described }

func (ruleCount) PlanModifyInt64(ctx context.Context, req planmodifier.Int64Request, resp *planmodifier.Int64Response) {
	if !recomputed(req.Plan, req.State, req.ConfigValue, req.PlanValue) {
		return
	}
	lists := []string{nameIngress, nameEgress}
	if !inputsChanged(ctx, req.Plan, req.State, lists, &resp.Diagnostics) {
		resp.PlanValue = req.StateValue
		return
	}
	if req.StateValue.IsNull() {
		return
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
		inputsChanged(ctx, req.Plan, req.State, []string{"consumers", nameCapacityGiB}, &resp.Diagnostics) {
		return
	}
	var consumers types.Map
	resp.Diagnostics.Append(req.Plan.GetAttribute(ctx, path.Root("consumers"), &consumers)...)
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
	return okState && okReason && okKind &&
		state.ValueString() == string(k0rdent.FileStoreConsumerStatusStateActive) && reason.IsNull() &&
		kind.ValueString() == string(k0rdent.ConsumerTypeIpAddress)
}

func planNoChangeOverUnreadAttributes(req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.State.Raw.IsNull() || req.Plan.Raw.IsNull() || req.Config.Raw.IsNull() || sameButOptIn(resp.Plan.Raw, req.State.Raw) {
		return
	}
	var planned, prior, configured map[string]tftypes.Value
	if resp.Plan.Raw.As(&planned) != nil || req.State.Raw.As(&prior) != nil || req.Config.Raw.As(&configured) != nil {
		return
	}
	for name, v := range planned {
		if name == allowReplaceAttribute || v.Equal(prior[name]) {
			continue
		}
		if v.IsKnown() || !configured[name].IsNull() {
			return
		}
	}
	kept := maps.Clone(prior)
	if optIn, guarded := planned[allowReplaceAttribute]; guarded {
		kept[allowReplaceAttribute] = optIn
	}
	resp.Plan.Raw = tftypes.NewValue(req.State.Raw.Type(), kept)
}
