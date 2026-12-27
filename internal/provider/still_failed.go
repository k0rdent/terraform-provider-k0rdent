package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// planStillFailed plans an update for a failed object that nothing would send
// a change to. Without one, Terraform never calls the provider, and the apply
// succeeds over the failure. The plan only warns, because Terraform makes this
// plan before a destroy too. The apply reads the object again and decides.
// ownedBy names the attribute of an object that the platform made, whose
// failure isn't this configuration's. It's "" for a kind without such objects.
func planStillFailed(ctx context.Context, kind, ownedBy string, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if resp.Diagnostics.HasError() || req.State.Raw.IsNull() || resp.Plan.Raw.IsNull() ||
		priorState(ctx, req.State) != failedState {
		return
	}
	if ownedBy != "" {
		if _, platform := platformOwner(ctx, ownedBy, "", req.State); platform {
			return
		}
	}
	if replacing, known := plannedReplacements(ctx, req, resp); !known || len(replacing) != 0 {
		return
	}
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(nameState), types.StringUnknown())...)
	resp.Diagnostics.AddWarning(stillFailedSummary(kind), "The platform reports it `failed`. The plan lists an update that reads it again. "+
		"If it's still `failed` then, the apply fails. "+stillFailedAdvice)
}

func stillFailedSummary(kind string) string { return fmt.Sprintf("The %s is failed", kind) }

const stillFailedAdvice = "The provider can't repair it. If the platform brings it back to `active`, the next apply succeeds. " +
	"To delete it and create it again, run `terraform apply -replace=<address>`."

// refuseStillFailed fails an apply that ends with the object failed. The row
// keeps what the read confirmed.
func refuseStillFailed(kind string, read createSettlement, diags *diag.Diagnostics) {
	if read.name == failedState {
		addAdvisedError(diags, stillFailedSummary(kind), stillFailedAdvice, read.failure)
	}
}
