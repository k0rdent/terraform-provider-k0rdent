package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
)

// A failed change is committed, so the object reads back with the configured
// values while they aren't in force. The plan sends them again.
func planRepair(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, kind, id string, keep ...string) {
	if resp.Diagnostics.HasError() || req.State.Raw.IsNull() || resp.Plan.Raw.IsNull() ||
		len(resp.RequiresReplace) != 0 || priorState(ctx, req.State) != failedState {
		return
	}
	planWaitOn(ctx, req, resp, failedState, keep...)
	warnRepairPlanned(&resp.Diagnostics, kind, id)
}

func warnRepairPlanned(diags *diag.Diagnostics, kind, id string) {
	diags.AddWarning(fmt.Sprintf("The last change to the %s failed", kind), redactDiagnosticText(fmt.Sprintf(
		"The platform reports that it couldn't apply the last change to %q, so the settings it lists may not be in force. "+
			"The plan sends the configured settings again. If they fail again, the apply reports the platform's reason.", id)))
}

// addStaleRepair reports a planned repair whose object somebody else changed
// since. Sending it would put the older settings back.
func addStaleRepair(diags *diag.Diagnostics, kind, id string) {
	diags.AddError(fmt.Sprintf("The %s changed after the plan", kind), redactDiagnosticText(fmt.Sprintf(
		"The plan was made while the last change to %q had failed. The platform now reports other settings than the plan read, "+
			"so something else changed them since. Nothing was sent. Plan again to see the current settings.", id)))
}
