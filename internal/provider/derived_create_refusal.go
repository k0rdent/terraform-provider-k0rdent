package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

const heldDerivedIDSummary = "The create token derives an ID already held in state"

const refusedDestroyAdvice = "`terraform destroy` plans this configuration first, so it's refused too. " +
	"To destroy without changing the configuration, run `terraform destroy -refresh=false`."

// plannedDerivedIDKey is the ID a create was planned with. Terraform hands a
// replacement's planned private data to its delete, so a delete that finds
// its own ID here would be followed by a create of the same ID. A plain
// destroy plans the delete on its own, and planHeldRow clears the key there.
var plannedDerivedIDKey = privateKey[string]{"planned_derived_id", "the planned derived ID"}

func heldStateID(ctx context.Context, state tfsdk.State) string {
	var id types.String
	if state.Raw.IsNull() || state.GetAttribute(ctx, path.Root("id"), &id).HasError() {
		return ""
	}
	return id.ValueString()
}

func addHeldDerivedIDError(id string, ds *diag.Diagnostics) {
	ds.AddAttributeError(path.Root(createTokenAttribute), heldDerivedIDSummary,
		fmt.Sprintf("This plan would create %q with the same ID as an object already held in state. "+
			"Change `create_token`, for example by adding a revision, to replace the object. "+
			"Use a new token for both create-before-destroy and destroy-first replacements.\n\n"+refusedDestroyAdvice, id))
}

func addReusedDerivedIDError(id string, ds *diag.Diagnostics) {
	ds.AddError(heldDerivedIDSummary,
		fmt.Sprintf("The replacement would delete %q and create an object with the same ID. No delete was sent. "+
			"Change `create_token`, for example by adding a revision, to replace the object. "+
			"To keep it, run `terraform untaint <address>`. To delete it, run `terraform destroy`.", id))
}
