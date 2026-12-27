package provider

import (
	"context"
	"errors"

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
	resp *resource.UpdateResponse) (scopedUpdate[M], bool) {
	// Finishing recovery clears the shared private marker.
	recovering := createUnsettled(ctx, req.Private)
	plan, prior, target, ok := ops.prepareUpdate(ctx, req, resp)
	if !ok {
		return scopedUpdate[M]{}, false
	}
	p := scopedPin(ctx, resp.Private, target, prior.scoped())
	p.updating = true
	ctx = watchPin(ctx, p)
	ctx = withPermit(ctx, func(ctx context.Context) error {
		return verifyLive(ctx, p, ops.reader(target, prior), func(body B) error {
			if observedSettlement(ops.states, body).outcome != settled {
				return errors.New("the object is not settled. Wait for readiness or for deletion to answer 404")
			}
			return nil
		})
	})
	observed, ok := ops.confirmUpdate(ctx, target, prior, req.Private, &resp.Diagnostics)
	if !ok && !recovering {
		return scopedUpdate[M]{}, false
	}
	if recovering && (!ok || observed.scoped().settlement.outcome != settled) {
		resp.Diagnostics.Append(unsettledCreateKey.set(ctx, resp.Private, true)...)
		if !ok {
			return scopedUpdate[M]{}, false
		}
		resp.Diagnostics.AddError("The "+ops.states.name+" changed after recovery", "The final read did not confirm readiness. No update was sent. For deletion, wait for 404 before planning again.")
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
