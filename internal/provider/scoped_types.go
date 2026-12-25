package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

type scopedOps[M scopedModel, B any] struct {
	meta                *Meta
	states              stateKind[B]
	parent, example     string
	provisioning        string
	reader              func(t clusterTarget, at M) stateRead[B]
	read                func(ctx context.Context, t clusterTarget, at, prior M) (M, bool, diag.Diagnostics)
	resumeRead          func(ctx context.Context, t clusterTarget, at, prior M) (M, bool, diag.Diagnostics)
	afterCreateRead     func(ctx context.Context, t clusterTarget, got M) diag.Diagnostics
	ownedBy, ownedValue string
	derivedDeletes      bool
	stateTags           func(M) (string, string)
	objectReceipt       func(B) string
	refused             func(ctx context.Context, t clusterTarget, at M, diags *diag.Diagnostics)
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
	// receiptDigest is empty for a kind with no tag to carry a receipt.
	receiptDigest string
	// tokenDigest is empty for a kind with no create token tag, and for a
	// row that never recorded one.
	tokenDigest string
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
