package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/createrun"
)

// planHeldRow records a plan for an object in state. A create of the same ID
// planned earlier belongs to a second address, so this is the last chance to
// refuse it.
func planHeldRow(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, meta *Meta, resourceType string) {
	rememberPriorCreateID(ctx, req.State, req.Private, meta, resourceType, &resp.Diagnostics)
	id := heldStateID(ctx, req.State)
	if id == "" {
		return
	}
	resp.Diagnostics.Append(plannedDerivedIDKey.clear(ctx, resp.Private)...)
	if meta != nil && meta.heldPlans.keep(id) {
		addHeldDerivedIDError(id, &resp.Diagnostics)
	}
}

// planHeldDerivedID reports whether the plan can use the derived ID. A
// tainted row's replacement only gets a warning, because the plan that
// `terraform destroy` makes first looks the same. The delete half of the
// replacement refuses instead (checkDerivedDelete).
func planHeldDerivedID(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, meta *Meta, scope derivedIDScope, id string) bool {
	if !holdsDerivedID(meta, scope, id) {
		return reservePlannedDerivedID(meta, scope.resourceType, id, &resp.Diagnostics)
	}
	// Terraform passes private data here only when it replaces an untainted row.
	if heldUID(ctx, req.Private) != "" || meta.heldPlans.create(id) {
		addHeldDerivedIDError(id, &resp.Diagnostics)
		return false
	}
	if !reserveHeldDerivedID(meta, scope.resourceType, id, &resp.Diagnostics) {
		return false
	}
	blockHeldCreate(meta, id, &resp.Diagnostics)
	resp.Diagnostics.AddAttributeWarning(path.Root(createTokenAttribute), heldDerivedIDSummary,
		fmt.Sprintf("%q is the ID of an object already held in state, which Terraform marked as tainted. "+
			"Applying this plan doesn't replace the object while the token stays the same. "+
			"Change `create_token`, for example by adding a revision, to replace it. "+
			"Use a new token for both create-before-destroy and destroy-first replacements. "+
			"To keep the object, run `terraform untaint <address>`.", id))
	return true
}

// blockHeldCreate stops this run's apply from creating or adopting the ID
// before the tainted object is deleted. Reading the row already did that,
// unless the row was imported and so has no create receipt.
func blockHeldCreate(meta *Meta, id string, ds *diag.Diagnostics) {
	reservation := openCreatingReservation(meta, id)
	if reservation.run == nil {
		return
	}
	if _, err := reservation.swap(createrun.Creation{}, createrun.Creation{Receipt: "tainted"}); err != nil {
		ds.AddWarning("Could not reserve the derived create ID", err.Error())
	}
}
