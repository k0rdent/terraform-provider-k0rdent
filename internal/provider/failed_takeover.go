package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
)

// A create without a row can find an object of its own that has failed. The
// apply always fails then, and it sends the object nothing: the platform takes
// a group change on a failed create and calls the result `active`. If the
// platform shows that the create is what failed, the object gets a row, which
// Terraform taints beside the error, so that the next plan replaces it.
// Otherwise it could be an object that was ready before, so nothing is recorded.

func addFailedCreateError(diags *diag.Diagnostics, kind, id, failure string) {
	diags.AddError(fmt.Sprintf("The %s's create failed", kind), redactDiagnosticText(fmt.Sprintf(
		"An earlier apply created %s %q, and its create failed: %s\n\nState records it, and the next plan replaces it. "+
			"With `create_before_destroy` the create would only find it again, so remove that setting first. Nothing was changed or deleted.",
		kind, id, failure)))
}

func addUnknownFailedError(diags *diag.Diagnostics, kind, id, failure, next string) {
	diags.AddError(fmt.Sprintf("The %s this apply found has failed", kind), redactDiagnosticText(fmt.Sprintf(
		"An earlier apply created %s %q, and the platform reports it as failed: %s\n\nThe platform doesn't show whether its create or a later change failed, "+
			"so the provider doesn't replace it. No state was recorded, and nothing was changed or deleted. %s",
		kind, id, failure, next)))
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
		addUnknownFailedError(diags, create.kind, made.id, failure, fmt.Sprintf(
			"To replace or delete it, import it first, %s:\n\n    terraform import <address> %s\n\n%s",
			addressHint(create.resourceName), create.importID(made.id), replaceAdvice(create.kind, create.resourceName)))
		return
	}
	diags.Append(recordUID(ctx, recording.private, made.uid)...)
	saveCreatedState(ctx, live, recording.state, recording.private, diags)
	addFailedCreateError(diags, create.kind, made.id, failure)
}
