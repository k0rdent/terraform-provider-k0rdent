package provider

import (
	"context"
	"fmt"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/filestore"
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
		state.Timeouts, state.OnCreateTimeout = plan.Timeouts, plan.OnCreateTimeout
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
	id := state.ID.ValueString()
	patch := fileStorePatch{
		target: target, id: id, grants: grants, prior: state, private: nextPrivate,
		watch: r.meta.fileStoreScope().Client.WatchFileStore(target.region, target.project, id, heldUID(ctx, priorPrivate)),
	}
	if grants.sends() && !patch.grantsStillAllowed(ctx, ds) {
		return false, false
	}
	capacityChanged := !plan.CapacityGiB.Equal(state.CapacityGiB)
	patch.restChanged = update.changed || capacityChanged
	if !grants.sends() && !patch.restChanged {
		return false, false
	}
	patch.body = updateRequest(ctx, plan, state, update.metadata, grants.sends(), ds)
	if ds.HasError() {
		return false, false
	}
	if update.observed.State.ValueString() == creatingState || state.State.ValueString() == creatingState && !update.observed.Etag.Equal(state.Etag) {
		if err := r.awaitStoreUpdate(ctx, &patch); err != nil {
			addWaitError(ds, "The file store did not settle before the change", err)
			return false, false
		}
	}
	applied := r.patch(ctx, &patch, ds)
	// Grants and capacity changes still need a readiness check, even if
	// the reply looks active. A metadata-only PATCH can finish synchronously.
	return true, applied && (patch.body.Consumers != nil || capacityChanged || !patch.settled)
}

// An import may have captured the provisioning ETag. A confirmed busy
// store must settle before PATCH, just as it must after a busy refusal.
func (r *fileStoreResource) awaitStoreUpdate(ctx context.Context, patch *fileStorePatch) error {
	read := r.reader(patch.target, patch.id)
	var latest *filestore.FileStore
	err := fileStoreStates.awaitSettled(ctx, r.meta.Wait, fileStoreProvisioning, func(ctx context.Context) (*filestore.FileStore, *http.Response, []byte, error) {
		got, resp, raw, err := read(ctx)
		latest = got
		return got, resp, raw, err
	})
	if err == nil {
		patch.body.Etag = etagAfterWait(ctx, latest, patch.prior, patch.body.Etag)
	}
	return err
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
