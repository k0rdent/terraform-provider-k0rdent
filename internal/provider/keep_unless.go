package provider

import (
	"context"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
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

func (k keepUnless) PlanModifyObject(ctx context.Context, req planmodifier.ObjectRequest, resp *planmodifier.ObjectResponse) {
	if k.keeps(ctx, req.Plan, req.State, req.ConfigValue, req.PlanValue, req.StateValue, &resp.Diagnostics) {
		resp.PlanValue = req.StateValue
	}
}
