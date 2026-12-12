package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/resource"
)

type scopedUpdate[M scopedModel] struct {
	ctx                   context.Context
	cancel                context.CancelFunc
	plan, prior, observed M
	target                clusterTarget
	metadata              metadataFields
	changed               bool
}

// beginScopedUpdate finishes interrupted creation for resume-only plans before starting the update timeout.
// The caller owns all writes and decides whether the resulting patch is needed.
func beginScopedUpdate[M interface {
	scopedModel
	metadata() tenantMetadata
}, B any](ctx context.Context, ops scopedOps[M, B], req resource.UpdateRequest,
	resp *resource.UpdateResponse, provisioning string) (scopedUpdate[M], bool) {
	plan, prior, target, ok := ops.prepareUpdate(ctx, req, resp, provisioning)
	if !ok {
		return scopedUpdate[M]{}, false
	}
	observed, ok := ops.confirmUpdate(ctx, target, prior, req.Private, &resp.Diagnostics)
	if !ok {
		return scopedUpdate[M]{}, false
	}
	diags := &resp.Diagnostics
	limit := plan.scoped().timeouts
	ctx, cancel := withTimeout(ctx, limit.Update, ops.meta.Wait.Timeout, diags)
	if diags.HasError() {
		cancel()
		return scopedUpdate[M]{}, false
	}
	fields, changed, patchDiags := plan.metadata().patch(ctx, prior.metadata())
	diags.Append(patchDiags...)
	if diags.HasError() {
		cancel()
		return scopedUpdate[M]{}, false
	}
	return scopedUpdate[M]{ctx: ctx, cancel: cancel, plan: plan, prior: prior, observed: observed,
		target: target, metadata: fields, changed: changed}, true
}
