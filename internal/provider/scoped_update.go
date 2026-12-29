package provider

import (
	"context"
	"errors"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

type scopedUpdate[M scopedModel] struct {
	ctx                   context.Context
	cancel                context.CancelFunc
	plan, prior, observed M
	target                clusterTarget
	metadata              metadataFields
	changed               bool
	takeover              bool // recovers an object that state doesn't hold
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
	p := heldPin(ctx, resp.Private, target, prior.scoped().id, prior.scoped().uid)
	p.updating = true
	ctx = watchPin(ctx, p)
	ctx = withPermit(ctx, func(ctx context.Context) error {
		return verifyLive(ctx, p, ops.reader(target, prior), func(body B) error { return ops.checkTakesUpdate(prior, body) })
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
	observed, ok = ops.awaitRunningChange(ctx, target, prior, observed, req.Private, diags)
	if !ok {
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

// checkTakesUpdate rejects a write if the object is unsettled and can't be
// repaired, or if it changed after the repair was planned.
func (o scopedOps[M, B]) checkTakesUpdate(prior M, body B) error {
	if o.staleRepair != nil && prior.scoped().state.ValueString() == failedState {
		if err := o.staleRepair(prior, body); err != nil {
			return err
		}
	}
	repairable := o.takesUpdate != nil && o.takesUpdate(body)
	if !repairable && observedSettlement(o.states, body).outcome != settled {
		return errors.New("the object is not settled. Wait for readiness or for deletion to answer 404")
	}
	return nil
}

// awaitRunningChange waits for a change the platform is still applying, then
// reads the object again. The write permit judges how that change ended.
func (o scopedOps[M, B]) awaitRunningChange(ctx context.Context, target clusterTarget, prior, observed M,
	private privateState, diags *diag.Diagnostics) (M, bool) {
	if o.takesUpdate == nil || observed.scoped().settlement.outcome != keepWaiting {
		return observed, true
	}
	read := o.reader(target, prior)
	err := waitFor(ctx, o.meta.Wait, "the "+o.states.name+" to finish the change already under way", func(ctx context.Context) (bool, error) {
		body, resp, raw, err := read(ctx)
		if err != nil {
			return false, err
		}
		if body == nil {
			return false, fmt.Errorf("reading the %s while waiting: %w", o.states.name, k0rdent.CheckResponse(resp, raw))
		}
		return observedSettlement(o.states, *body).outcome != keepWaiting, nil
	})
	if err != nil {
		addWaitError(diags, fmt.Sprintf("The %s did not settle before the change", o.states.name), err)
		return observed, false
	}
	return o.confirmUpdate(ctx, target, prior, private, diags)
}

func readTagUpdateTarget[B any](ctx context.Context, kind, id string, read stateRead[B], diags *diag.Diagnostics) *B {
	current, readDiags := readObject(ctx, kind, read)
	diags.Append(readDiags...)
	if diags.HasError() {
		return nil
	}
	if current == nil {
		diags.AddError(fmt.Sprintf("The %s disappeared before the update", kind), fmt.Sprintf(
			"Reading %q before updating its tags answered 404. No update was sent. Run a fresh plan to reconcile state.", id))
	}
	return current
}
