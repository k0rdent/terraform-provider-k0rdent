package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func (r *fileStoreResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	defer preservePlannedValues(ctx, req.Plan, &resp.State, &resp.Diagnostics)
	defer recordUpdatedOwnership(ctx, resp)
	defer recordUpdatedOptIn(ctx, r.meta, req, resp)
	if onlyOptIn(req) {
		return
	}
	o := r.ops()
	update, ok := beginScopedUpdate(ctx, o, req, resp)
	if !ok {
		return
	}
	defer update.cancel()
	ctx, plan, state, target := update.ctx, update.plan, update.prior, update.target
	sent, needsWait := r.writeFileStoreUpdate(update, req.Private, resp.Private, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	if !sent {
		state.Timeouts, state.OnCreateTimeout, state.AdoptUID = plan.Timeouts, plan.OnCreateTimeout, plan.AdoptUID
		resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
		return
	}
	const what, summary = "the file store to settle", "The file store did not settle after the change"
	if needsWait {
		if err := o.wait(ctx, target, state, what); err != nil {
			addWaitError(&resp.Diagnostics, summary, err)
			return
		}
	}
	// Read the checked store once for exports and grant diagnostics. A new
	// reconciliation after our change settled belongs to another writer.
	next, ok := readSettled(func() (fileStoreModel, bool, diag.Diagnostics) {
		return r.read(ctx, target, state.ID.ValueString(), plan)
	}, "The file store disappeared during the update",
		fmt.Sprintf("Reading %q after the change answered 404.", state.ID.ValueString()), &resp.Diagnostics)
	if ok {
		resp.Diagnostics.Append(recordStoppedChange(ctx, resp.Private, next)...)
		resp.Diagnostics.Append(resp.State.Set(ctx, &next)...)
		warnOnConsumerFailures(ctx, next, &resp.Diagnostics)
	}
}

func (r *fileStoreResource) writeFileStoreUpdate(update scopedUpdate[fileStoreModel], priorPrivate privateState,
	nextPrivate privateWriter, ds *diag.Diagnostics) (sent, needsWait bool) {
	ctx, plan, state, target := update.ctx, update.plan, update.prior, update.target
	grants, ok := planGrantChange(ctx, plan, state, priorPrivate, ds)
	if !ok {
		return false, false
	}
	repairing := stoppedChange(ctx, priorPrivate)
	to := plan.CapacityGiB.ValueInt64()
	id := state.ID.ValueString()
	if fileStoreCapacityRefused(update, priorPrivate, to, ds) {
		return false, false
	}
	patch := fileStorePatch{
		target: target, id: id, grants: grants, prior: state, private: nextPrivate, takeover: update.takeover,
		watch: r.meta.fileStoreScope().Client.WatchFileStore(target.region, target.project, id, heldUID(ctx, priorPrivate)),
	}
	if grants.sends() && !patch.grantsStillAllowed(ctx, ds) {
		return false, false
	}
	capacityChanged := !plan.CapacityGiB.Equal(state.CapacityGiB)
	patch.restChanged = update.changed || capacityChanged || repairing
	if !grants.sends() && !patch.restChanged {
		return false, false
	}
	patch.body = updateRequest(ctx, plan, state, update.metadata, grants.sends(), ds)
	if ds.HasError() {
		return false, false
	}
	// The platform updates the etag when it completes an operation such as a
	// create or an automatic grant repair.
	patch.body.Etag = etagOver(ctx, update.observed, state, patch.body.Etag)
	ds.Append(recordUndeliveredFrom(ctx, priorPrivate, nextPrivate, update.observed, to)...)
	if ds.HasError() {
		return false, false
	}
	applied := r.patch(ctx, &patch, ds)
	// Grants and capacity changes still need a readiness check, even if
	// the reply looks active. A metadata-only PATCH can finish synchronously.
	return true, applied && (patch.body.Consumers != nil || capacityChanged || repairing || !patch.settled)
}

// fileStoreCapacityRefused keeps both the live and recorded size checks before a write.
func fileStoreCapacityRefused(update scopedUpdate[fileStoreModel], private privateState, to int64, ds *diag.Diagnostics) bool {
	id := update.prior.ID.ValueString()
	observed := update.observed
	holds := observed.CapacityGiB.ValueInt64()
	return update.takeover && refuseShrinkingTakeover(holds, to, id, ds) ||
		!capacityChangeAllowed(update.ctx, private, observed, to, ds) ||
		refuseGrownStore(observed.settlement, holds, to, id, ds)
}

func capacityChangeAllowed(ctx context.Context, private privateState, state fileStoreModel, to int64, diags *diag.Diagnostics) bool {
	from := state.CapacityGiB.ValueInt64()
	earlier, known := expansionStoppedFrom(ctx, private, state, diags)
	if to < from && (!known || to < earlier) {
		addUnknownExpansion(diags, state.ID.ValueString(), from, to)
		return false
	}
	return true
}

func updateRequest(ctx context.Context, plan, state fileStoreModel, md metadataFields, sendConsumers bool, diags *diag.Diagnostics) k0rdent.FileStoreUpdateRequest {
	capacity := plan.CapacityGiB.ValueInt64()
	body := k0rdent.FileStoreUpdateRequest{
		DisplayName: md.DisplayName,
		Description: md.Description,
		CapacityGiB: &capacity,
		Etag:        optionalString(state.Etag),
	}
	// An omitted consumers field keeps the current grants. A replacement sends an array.
	if sendConsumers {
		body.Consumers = plannedConsumers(consumersOf(ctx, plan.Consumers, diags)).Replacement()
	}
	return body
}
