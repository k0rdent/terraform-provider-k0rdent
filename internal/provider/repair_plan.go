package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
)

// planRepair schedules a retry after a failed change. The platform can report
// the configured values before they take effect, so apply resends them even if
// the values match.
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

// addStaleRepair reports that the object changed after the repair was planned.
// Retrying would overwrite the newer settings.
func addStaleRepair(diags *diag.Diagnostics, kind, id string) {
	diags.AddError(fmt.Sprintf("The %s changed after the plan", kind), redactDiagnosticText(fmt.Sprintf(
		"The plan was made while the last change to %q had failed. The platform now reports other settings than the plan read, "+
			"so something else changed them since. Nothing was sent. Plan again to see the current settings.", id)))
}
