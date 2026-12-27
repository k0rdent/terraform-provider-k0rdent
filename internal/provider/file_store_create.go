package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/filestore"
)

func (r *fileStoreResource) createPlace(target clusterTarget) scopedCreateTarget {
	return scopedCreateTarget{
		target: target, resourceType: fileStoreResourceSuffix, meta: r.meta, kind: fileStoreKind,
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
	state, ok := finish.run(ctx, create, createRecordingOf(r.meta, req, resp))
	if !ok {
		return
	}
	warnOnConsumerFailures(ctx, state, &resp.Diagnostics)
}
