package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/resource"
)

// onlyLocalWhileDeleting reports an update that changes nothing but settings
// of the provider's own, such as `adopt_uid`, over an object the plan read as
// `deleting`. There's nothing to send, and the object can go at any moment, so
// the apply records the settings without a read. The next refresh drops the
// row once the object is gone. An unfinished create is refused elsewhere.
func onlyLocalWhileDeleting(ctx context.Context, req resource.UpdateRequest) bool {
	return priorState(ctx, req.State) == stateDeleting && !createUnsettled(ctx, req.Private) &&
		onlyResume(req.Plan.Raw, req.State.Raw)
}
