package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/resource"
)

// onlyLocalWhileDeleting reports whether an update to a deleting object
// changes only provider settings and the create has finished. Apply can record
// those settings without rereading the object. The next refresh drops the row
// if the object is gone.
func onlyLocalWhileDeleting(ctx context.Context, req resource.UpdateRequest) bool {
	return priorState(ctx, req.State) == stateDeleting && !createUnsettled(ctx, req.Private) &&
		onlyResume(req.Plan.Raw, req.State.Raw)
}
