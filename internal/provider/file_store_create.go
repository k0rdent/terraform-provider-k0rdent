package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/filestore"
)

func (r *fileStoreResource) createPlace(target clusterTarget) scopedCreateTarget {
	return scopedCreateTarget{
		target: target, resourceType: fileStoreResourceSuffix, meta: r.meta, kind: fileStoreKind,
		list: leftoversIn(func(ctx context.Context, ds *diag.Diagnostics) ([]filestore.FileStore, bool) {
			return listFileStores(ctx, r.meta, target, ds)
		}, func(fs filestore.FileStore) leftover {
			return leftover{id: fs.Id, uid: uidOf(fs.Uid), state: stateString(fs.State)}
		}),
	}
}

func (r *fileStoreResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	r.ops().runCreate(ctx, req, resp, r.createScoped)
}

func (r *fileStoreResource) createScoped(ctx context.Context, target clusterTarget, plan fileStoreModel, req resource.CreateRequest, resp *resource.CreateResponse) {
	place := r.createPlace(target)
	key, ok := scopedCreateKey(ctx, req.Config, plan.ID, place, &resp.Diagnostics)
	if !ok {
		return
	}
	body := k0rdent.FileStoreCreateRequest{
		Id:          &key.id,
		ShareType:   plan.ShareType.ValueString(),
		CapacityGiB: plan.CapacityGiB.ValueInt64(),
		Consumers:   plannedConsumers(consumersOf(ctx, plan.Consumers, &resp.Diagnostics)).Optional(),
	}
	md := plan.metadata().textFields()
	body.DisplayName, body.Description = md.DisplayName, md.Description

	held := &heldAnswer[filestore.FileStore]{}
	create := fileStoreStates.newCreate("createFileStore", key, scopedImportID(target))
	create.place = place
	create.waitDeleting = func(ctx context.Context, id string) error {
		return fileStoreStates.awaitNameFree(ctx, r.meta.Wait, r.reader(target, id))
	}
	create.send = func(ctx context.Context) createAnswer {
		store, answer, err := managedExchange(ctx, func(ctx context.Context) (filestore.FileStore, behavior.Response, error) {
			return r.meta.fileStoreScope().Client.CreateFileStore(ctx, target.region, target.project, body)
		})
		if filestore.IsWriteScopeMismatch(err) {
			return createAnswer{rejected: err}
		}
		response, raw, err := sdkHTTPResult(answer, err)
		held.answeredWith(&store, uidOf(store.Uid), err)
		return createAnswer{id: store.Id, uid: uidOf(store.Uid), resp: response, body: raw, err: err}
	}
	create.lookup = func(ctx context.Context, id string) createLookup {
		return held.lookup(ctx, r.reader(target, id), func(found *filestore.FileStore) createLookup {
			// The ID is the store's only proof, so the body must name it.
			l := namedCreateLookup(found.Id, uidOf(found.Uid))
			l.state = stateString(found.State)
			return l
		})
	}
	create.timeoutID = timeoutMetadataID("fileStoreId")
	finish := newCreateFinish(target, plan, fileStoreProvisioning, func(ctx context.Context, target clusterTarget, id, what string) error {
		return r.waitForSettled(ctx, target, id, what, held)
	}, r.read)
	finish.keepOnTimeout = keepsOnTimeout(plan.OnCreateTimeout)
	finish.held = heldCreateOf(held, fileStoreStates, func(ctx context.Context, got filestore.FileStore) (fileStoreModel, diag.Diagnostics) {
		return projectFileStore(ctx, got, plan)
	})
	// A failed resize or delete leaves another state.
	finish.createFailed = func(fileStoreModel) bool { return true }
	// Nothing works on a stopped change, so waiting doesn't help. The claim sends
	// it again, and the read after that has to show a settled store.
	finish.repairs = func(got fileStoreModel) bool { return got.stopped }
	claimable := fileStoreStates
	claimable.ready = func(fs filestore.FileStore) (bool, error) {
		if fs.ChangeStopped() {
			return true, nil
		}
		return fileStoreApplied(fs)
	}
	finish.claimWait = func(ctx context.Context, made createdAs) error {
		return claimable.awaitSettled(ctx, r.meta.Wait, fileStoreProvisioning, held.through(r.claimed(target, made, key)))
	}
	finish.claim = func(ctx context.Context, made createdAs) diag.Diagnostics {
		return r.finishFileStoreClaim(ctx, target, made, key, plan, resp.Private)
	}
	finish.claimed = func(ctx context.Context, made createdAs) (fileStoreModel, diag.Diagnostics, diag.Diagnostics) {
		got, failed := r.readClaimed(ctx, r.claimed(target, made, key), plan)
		if failed.HasError() {
			return got, nil, failed
		}
		return got, fileStoreClaimDiffers(ctx, plan, got), failed
	}
	state, ok := finish.run(ctx, create, createRecordingOf(r.meta, req, resp))
	if !ok {
		return
	}
	warnOnConsumerFailures(ctx, state, &resp.Diagnostics)
}

func (r *fileStoreResource) claimed(target clusterTarget, made createdAs, key createKey) stateRead[filestore.FileStore] {
	return claimedCreateReader(r.reader(target, made.id), key, made, func(fs *filestore.FileStore) (string, string, string) {
		return fs.Id, uidOf(fs.Uid), ""
	})
}

// finishFileStoreClaim sends a store that an earlier run created the changes
// made since: its size, its consumers, its name and its description.
func (r *fileStoreResource) finishFileStoreClaim(ctx context.Context, target clusterTarget, made createdAs, key createKey, plan fileStoreModel,
	private privateWriter) diag.Diagnostics {
	read := r.claimed(target, made, key)
	prior, ds := r.readClaimed(ctx, read, plan)
	if ds.HasError() {
		return ds
	}
	refuseDifferentSettings(&ds, fileStoreKind, fileStoreFixedSetting(plan, prior))
	md, changed, d := plan.metadata().takeover(ctx, prior.metadata())
	ds.Append(d...)
	held, err := setPrivateValue(nil, uidKey.name, made.uid)
	if err == nil && prior.stopped {
		held, err = setPrivateValue(held, stoppedChangeKey.name, true)
	}
	if err != nil {
		ds.AddError("Could not prepare the file store's update", err.Error())
	}
	ctx, cancel := withTimeout(ctx, plan.Timeouts.Update, r.meta.Wait.Timeout, &ds)
	defer cancel()
	if ds.HasError() {
		return ds
	}
	want, from := plan.keepingConsumers(ctx, prior)
	update := scopedUpdate[fileStoreModel]{ctx: ctx, plan: want, prior: from, observed: from, target: target, metadata: md, changed: changed}
	sent, needsWait := r.writeFileStoreUpdate(update, rawPrivate(held), private, &ds)
	if ds.HasError() || !sent {
		return ds
	}
	if needsWait {
		if err := fileStoreStates.awaitSettled(ctx, r.meta.Wait, "the file store to settle", read); err != nil {
			addWaitError(&ds, "The file store did not settle after the change", err)
			warnClaimRetry(&ds)
			return ds
		}
	}
	next, d := r.readClaimed(ctx, read, plan)
	ds.Append(d...)
	if !ds.HasError() {
		ds.Append(fileStoreClaimDiffers(ctx, plan, next)...)
	}
	return ds
}

// keepingConsumers is the plan and the store it is compared with in a takeover.
// Consumers that the configuration leaves out stay as they are: the plan gets
// the store's own, and without their status no failed grant is sent again.
func (m fileStoreModel) keepingConsumers(ctx context.Context, live fileStoreModel) (plan, from fileStoreModel) {
	if leftOut(m.Consumers) {
		m.Consumers, live.ConsumerStatus = live.Consumers, types.MapNull(live.ConsumerStatus.ElementType(ctx))
	}
	return m, live
}

func fileStoreClaimDiffers(ctx context.Context, plan, have fileStoreModel) diag.Diagnostics {
	_, differs, ds := plan.metadata().takeover(ctx, have.metadata())
	refuseDifferentSettings(&ds, fileStoreKind, fileStoreFixedSetting(plan, have))
	if differs || !plan.CapacityGiB.Equal(have.CapacityGiB) || !leftOut(plan.Consumers) && !plan.Consumers.Equal(have.Consumers) {
		ds.AddError("The claimed file store did not reach the planned settings",
			"The platform still reports another size, name, description or consumer list after the update.")
	}
	return ds
}

func (r *fileStoreResource) readClaimed(ctx context.Context, read stateRead[filestore.FileStore], plan fileStoreModel) (fileStoreModel, diag.Diagnostics) {
	got, ds := readObject(ctx, fileStoreKind, read)
	if ds.HasError() {
		return fileStoreModel{}, ds
	}
	out, projected := projectFileStore(ctx, *got, plan)
	ds.Append(projected...)
	return out, ds
}
