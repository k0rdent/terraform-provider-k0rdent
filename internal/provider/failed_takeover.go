package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
)

// During takeover of a failed object with no state row, the provider sends no
// changes. A security group change could make the platform report `active`
// even after a failed create. If the platform confirms that creation failed,
// the provider returns a row with the error so Terraform taints it for
// replacement. Otherwise the object may have been ready before, so the
// provider returns the error without a row.

// addFailedCreateError reports a create that failed. keep says how to keep the
// object, for a kind that can.
func addFailedCreateError(diags *diag.Diagnostics, kind, id, failure, keep string) {
	diags.AddError(fmt.Sprintf("The %s's create failed", kind), redactDiagnosticText(fmt.Sprintf(
		"An earlier apply created %s %q, and its create failed: %s\n\nState records it, and the next plan replaces it. "+
			"With `create_before_destroy` the create would only find it again, so remove that setting first. Nothing was changed or deleted.%s",
		kind, id, failure, keep)))
}

const unknownFailedCause = "The platform doesn't show whether its create or a later change failed, so the provider doesn't replace it."

func addUnknownFailedError(diags *diag.Diagnostics, kind, id, failure, cause, next string) {
	diags.AddError(fmt.Sprintf("The %s this apply found has failed", kind), redactDiagnosticText(fmt.Sprintf(
		"An earlier apply created %s %q, and the platform reports it as failed: %s\n\n%s "+
			"No state was recorded, and nothing was changed or deleted. %s",
		kind, id, failure, cause, next)))
}

// unsettledTakeover ends a takeover whose object didn't settle. Only an object
// whose create provably failed gets a row.
func (f createFinish[M]) unsettledTakeover(ctx context.Context, create convergingCreate, made createdAs, waitErr error, recording createRecording) {
	diags := recording.diags
	live, _, held := f.heldAnswer(ctx, made.uid)
	if !held || live.scoped().state.ValueString() != failedState {
		addClaimProvisionError(diags, create.kind,
			fmt.Sprintf("The claimed %s did not finish provisioning", create.kind), waitErr)
		return
	}
	failure := waitErrorDetail(waitErr)
	if f.createFailed == nil || !f.createFailed(live) {
		addUnknownFailedError(diags, create.kind, made.id, failure, unknownFailedCause, fmt.Sprintf(
			"To replace or delete it, import it first, %s:\n\n%s\n\n%s",
			addressHint(create.resourceName), shellCommands("    terraform import '<address>' "+create.importID(made.id)),
			replaceAdvice(create.kind, create.resourceName)))
		return
	}
	diags.Append(recordUID(ctx, recording.private, made.uid)...)
	saveCreatedState(ctx, live, recording.state, recording.private, diags)
	addFailedCreateError(diags, create.kind, made.id, failure, "")
}
