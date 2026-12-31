package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
)

// refuseAtApply turns the errors of an in-place change into warnings. The
// update makes the same checks before it sends anything. `terraform destroy`
// plans the configuration first, so an error would stop it.
//
// A create and a replacement keep their errors. Terraform deposes the old
// object before it plans the create half of a create_before_destroy
// replacement again. If the refusal comes that late, the row stays deposed, and
// the next apply deletes the object even after the edit is undone.
func refuseAtApply(ctx context.Context, kind string, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, found diag.Diagnostics) {
	replacements, known := plannedReplacements(ctx, req, resp)
	if !found.HasError() || req.State.Raw.IsNull() || !known || len(replacements) != 0 {
		resp.Diagnostics.Append(explained(found, refusedDestroyAdvice)...)
		return
	}
	appendAsWarnings(&resp.Diagnostics, explained(found,
		fmt.Sprintf("The apply refuses this in-place change and changes nothing on this %s. `terraform destroy` isn't affected.", kind)+dependentsGoFirst(kind)))
}

// dependentsGoFirst belongs to every warning about an edit that the apply will
// refuse. Terraform deletes what follows the edited value before it asks for
// the update, and the provider can't see those objects.
func dependentsGoFirst(kind string) string {
	return fmt.Sprintf(" But if this plan also deletes or replaces something that depends on this %s, Terraform deletes that first, "+
		"and the refusal doesn't bring it back. In that case, don't apply this plan. Undo the edit and plan again.", kind)
}

// explained adds a paragraph to each error in found.
func explained(found diag.Diagnostics, outcome string) (out diag.Diagnostics) {
	for _, d := range found {
		if d.Severity() == diag.SeverityError {
			text := diag.NewErrorDiagnostic(d.Summary(), d.Detail()+"\n\n"+outcome)
			if attributed, ok := d.(diag.DiagnosticWithPath); ok {
				d = diag.WithPath(attributed.Path(), text)
			} else {
				d = text
			}
		}
		out.Append(d)
	}
	return out
}
