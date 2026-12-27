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

// The replacement guard in a tenant-state resource.
//
// The resource declares `allow_replace` (declareReplacementGuard) and calls
// four steps. guardPlan ends its ModifyPlan, recordOptIn ends its Create and
// Read, and an Update starts with recordUpdatedOptIn and onlyOptIn. The opt-in
// is configuration the platform never sees, so state takes it from the plan,
// keeps it through a read, and keeps the old one when an update fails.

// guardPlan is deferred from ModifyPlan, so it judges the plan Terraform will
// act on, with the scope resolved and every value the resource set in place:
// the replacement refusal, then the create guard for a kind that reads its
// configured id first.
func guardPlan(ctx context.Context, r any, what tenantState, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	guardReplacement(ctx, what, req, resp)
	if c, ok := r.(createGuard); ok && req.State.Raw.IsNull() && !resp.Plan.Raw.IsNull() &&
		!resp.Diagnostics.HasError() && !replacementAllowed(ctx, req.Config) {
		c.refuseExisting(ctx, resp.Plan, req.Config, &resp.Diagnostics)
	}
}

// createGuard is a kind whose plan to create reads the configured id first.
//
// Terraform plans the replacement of a tainted object as a create, with no prior
// state, and `terraform destroy` runs that same plan first to refresh state, so a
// plan can't tell a replacement, a destroy's refresh or a new object apart. A
// refusal here would block the destroy of a tainted object, so one a Terraform
// apply made passes with a warning that says what applying the plan does and the
// untaint that keeps it instead. A cluster shows that by this provider's create
// token, an instance group by its state alone since it has no tags, and a cluster
// without the token was made some other way and is refused. `allow_replace` opts
// out. See resume.go.
type createGuard interface {
	refuseExisting(ctx context.Context, plan tfsdk.Plan, config tfsdk.Config, diags *diag.Diagnostics)
}

// recordOptIn writes into state the opt-in from, unless the row is gone.
func recordOptIn(ctx context.Context, from attributeGetter, state *tfsdk.State, diags *diag.Diagnostics) {
	if state.Raw.IsNull() {
		return
	}
	var allow types.Bool
	diags.Append(from.GetAttribute(ctx, path.Root(allowReplaceAttribute), &allow)...)
	diags.Append(state.SetAttribute(ctx, path.Root(allowReplaceAttribute), allow)...)
}

// recordUpdatedOptIn is recordOptIn for an update: the plan's opt-in once the
// change finished, prior state's when it didn't.
func recordUpdatedOptIn(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var from attributeGetter = req.Plan
	if resp.Diagnostics.HasError() {
		from = req.State
	}
	recordOptIn(ctx, from, &resp.State, &resp.Diagnostics)
}

// onlyOptIn says an update changes the opt-in alone. Prior state answers it,
// and nothing is sent.
func onlyOptIn(req resource.UpdateRequest) bool {
	return sameButOptIn(req.Plan.Raw, req.State.Raw)
}

// sameButOptIn says two values differ in `allow_replace` at most, the one
// attribute the platform never sees and a plan compared with state ignores.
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

// attributeGetter is what tfsdk.State and tfsdk.Plan share.
type attributeGetter interface {
	GetAttribute(ctx context.Context, p path.Path, target interface{}) diag.Diagnostics
}
