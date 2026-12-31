package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// addressedKind is a resource type, with the attributes that qualify its ID.
type addressedKind struct {
	resourceType, project, parent string
}

type scopedOps[M scopedModel, B any] struct {
	meta                *Meta
	states              stateKind[B]
	parent, example     string
	provisioning        string
	addressed           addressedKind // Unset for a kind without an ID of its own.
	reader              func(t clusterTarget, at M) stateRead[B]
	read                func(ctx context.Context, t clusterTarget, at, prior M) (M, bool, diag.Diagnostics)
	resumeRead          func(ctx context.Context, t clusterTarget, at, prior M) (M, bool, diag.Diagnostics)
	afterCreateRead     func(ctx context.Context, t clusterTarget, got M) diag.Diagnostics
	ownedBy, ownedValue string
	refused             func(ctx context.Context, t clusterTarget, at M, diags *diag.Diagnostics)
	blockersLeave       func(t clusterTarget, at M) func(context.Context) bool // See deleteRequest.
	// stops reports whether a replacement must skip deletion. See nameView.
	stops func(ctx context.Context, req resource.DeleteRequest, diags *diag.Diagnostics) bool

	// takesUpdate reports a failed change that the platform's own state guard
	// lets the next update repair. A kind that sets it also waits for a change
	// that's still running before it writes.
	takesUpdate func(B) bool
	// staleRepair refuses to repair an object that no longer holds the settings
	// whose change failed. File stores have an etag for this.
	staleRepair func(prior M, body B) error
	// sameFailure checks whether creation is still the reason for the object's
	// failure. It's nil when the resource state alone identifies
	// the failed operation.
	sameFailure func(ctx context.Context, private privateState, body B) bool
}

type scopedModel interface {
	scoped() scopedFields
}

type scopedFields struct {
	region, project types.String
	id              string
	uid             string
	state           types.String
	timeouts        timeouts.Value
	settlement      createSettlement
}

// Keep the wire verdict with the projected model. A later GET can have a
// different UID, readiness, grant status or lifecycle.
type createSettlement struct {
	name    string
	outcome verdict
	failure error
}

func (o scopedOps[M, B]) importIDFormat(target clusterTarget) string {
	if o.parent != "" {
		return nestedScopedImportID(target, "<"+o.parent+">")("<id>")
	}
	return scopedImportID(target)("<id>")
}
