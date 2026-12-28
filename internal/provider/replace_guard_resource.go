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

// guardPlan returns what the plan of a create found under its name.
func guardPlan(ctx context.Context, r any, what tenantState, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) (seen seenCreate) {
	guardReplacement(ctx, what, req, resp)
	if c, ok := r.(createGuard); ok && isCreatePlan(req, resp) && !resp.Diagnostics.HasError() {
		seen = c.refuseExisting(ctx, resp.Plan, req.Config, &resp.Diagnostics)
	}
	return seen
}

// A destroy's refresh plans like a tainted replacement, so refuseExisting can't simply refuse.
type createGuard interface {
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

// A delete has no resource config, even when a different instance is being
// imported in the same plan. Use the current provider configuration, never
// the previous row or the order in which Core visits the resources.
func (m *Meta) guardAdoptionPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if m == nil || !m.adoptOnly || resp.Diagnostics.HasError() {
		return
	}
	if resp.Plan.Raw.IsNull() {
		if mark, _ := takenOverKey.get(ctx, req.Private); m.takeovers.heldElsewhere(rowUID(ctx, req, &resp.Diagnostics), mark) {
			return // Its delete sends nothing.
		}
		resp.Diagnostics.AddError("Adopt-only cannot delete a resource",
			"The provider has `adopt_only = true`. This also protects instances missing from configuration. For intentional teardown, set it to false on the separate destroy run.")
		return
	}
	if req.State.Raw.IsNull() && isAdoptOnly(ctx, req.Config) {
		return // A create with the resource's own `adopt_only` sends no writes.
	}
	// The framework adds attribute replacement paths after ModifyPlan.
	// Check the same modifiers as the ordinary replacement guard, even
	// with allow_replace. Core also plans forced replacements as creates.
	replacing, known := plannedReplacements(ctx, req, resp)
	if req.State.Raw.IsNull() || !known || len(replacing) != 0 {
		resp.Diagnostics.AddError("Adopt-only cannot create or replace a resource",
			"The provider has `adopt_only = true`. Adoption requires an existing state row or an import block.")
	}
}
