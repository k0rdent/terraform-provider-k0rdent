package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func guardPlan(ctx context.Context, r any, what tenantState, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	guardReplacement(ctx, what, req, resp)
	if c, ok := r.(createGuard); ok && req.State.Raw.IsNull() && !resp.Plan.Raw.IsNull() &&
		!resp.Diagnostics.HasError() && !replacementAllowed(ctx, req.Config) {
		c.refuseExisting(ctx, resp.Plan, req.Config, &resp.Diagnostics)
	}
}

// A destroy's refresh plans like a tainted replacement, so refuseExisting can't simply refuse.
type createGuard interface {
	refuseExisting(ctx context.Context, plan tfsdk.Plan, config tfsdk.Config, diags *diag.Diagnostics)
}

func recordOptIn(ctx context.Context, from attributeGetter, state *tfsdk.State, diags *diag.Diagnostics) {
	if state.Raw.IsNull() {
		return
	}
	var allow types.Bool
	diags.Append(from.GetAttribute(ctx, path.Root(allowReplaceAttribute), &allow)...)
	diags.Append(state.SetAttribute(ctx, path.Root(allowReplaceAttribute), allow)...)
}

func recordUpdatedOptIn(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var from attributeGetter = req.Plan
	if resp.Diagnostics.HasError() {
		from = req.State
	}
	recordOptIn(ctx, from, &resp.State, &resp.Diagnostics)
}

func onlyOptIn(req resource.UpdateRequest) bool {
	return sameButOptIn(req.Plan.Raw, req.State.Raw)
}

func sameButOptIn(a, b tftypes.Value) bool {
	if a.IsNull() || b.IsNull() || !a.IsKnown() || !b.IsKnown() {
		return a.Equal(b)
	}
	var x, y map[string]tftypes.Value
	if a.As(&x) != nil || b.As(&y) != nil || len(x) != len(y) {
		return a.Equal(b)
	}
	for name, v := range x {
		if name != allowReplaceAttribute && !v.Equal(y[name]) {
			return false
		}
	}
	return true
}

type attributeGetter interface {
	GetAttribute(ctx context.Context, p path.Path, target interface{}) diag.Diagnostics
}
