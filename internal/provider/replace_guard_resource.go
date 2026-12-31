package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// guardPlan returns what the plan of a create found under its name.
func guardPlan(ctx context.Context, r any, what tenantState, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) (seen seenCreate) {
	guardReplacement(ctx, what, req, resp)
	if c, ok := r.(createGuard); ok && isCreatePlan(req, resp) && !resp.Diagnostics.HasError() {
		seen = c.refuseExisting(createsFrom(ctx, c.providerMeta(), req), resp.Plan, req.Config, &resp.Diagnostics)
	}
	return seen
}

// A destroy's refresh plans like a tainted replacement, so refuseExisting can't simply refuse.
type createGuard interface {
	providerMeta() *Meta
	refuseExisting(ctx context.Context, plan tfsdk.Plan, config tfsdk.Config, diags *diag.Diagnostics) seenCreate
}

func recordOptIn(ctx context.Context, from attributeGetter, state *tfsdk.State, diags *diag.Diagnostics) {
	if state.Raw.IsNull() || state.Schema.GetAttributes()[allowReplaceAttribute] == nil {
		return
	}
	var allow types.Bool
	diags.Append(from.GetAttribute(ctx, path.Root(allowReplaceAttribute), &allow)...)
	diags.Append(state.SetAttribute(ctx, path.Root(allowReplaceAttribute), allow)...)
}

// Record the replacement choice before syncing identity so both reflect the final state.
func recordUpdatedOptIn(ctx context.Context, meta *Meta, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	defer syncIdentity(ctx, meta, resp.Identity, &resp.Diagnostics, &resp.State)
	var from attributeGetter = req.Plan
	if resp.Diagnostics.HasError() {
		from = req.State
	}
	recordOptIn(ctx, from, &resp.State, &resp.Diagnostics)
}

func onlyOptIn(req resource.UpdateRequest) bool {
	return sameButOptIn(req.Plan.Raw, req.State.Raw)
}

type attributeGetter interface {
	GetAttribute(ctx context.Context, p path.Path, target interface{}) diag.Diagnostics
}
