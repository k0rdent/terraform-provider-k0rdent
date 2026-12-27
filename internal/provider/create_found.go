package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

const importRecoveryTaintCaveat = "Terraform hides taint from this lookup, so the provider can't tell an object " +
	"this state holds tainted from a create from empty state. If this state holds it tainted, Terraform plans " +
	"to replace it. If this state doesn't hold it, applying fails with \"already exists\" and deletes nothing.\n\n"

func plannedKey(ctx context.Context, config tfsdk.Config, id string, derived, tagged bool, ds *diag.Diagnostics) (createKey, bool) {
	key := createKey{id: id, derived: derived, hasTags: tagged}
	token := types.StringNull()
	if tagged || derived {
		token = configuredCreateToken(ctx, config, ds)
	}
	adopt := configuredAdoptUID(ctx, config, ds)
	if ds.HasError() || token.IsUnknown() || adopt.IsUnknown() {
		return key, false
	}
	key.adoptUID = adopt.ValueString()
	key.durableToken = !token.IsNull()
	if tagged {
		key.token = token.ValueString()
	}
	return key, true
}

func isCreatePlan(req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) bool {
	return req.State.Raw.IsNull() && !resp.Plan.Raw.IsNull()
}
