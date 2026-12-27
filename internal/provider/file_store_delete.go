package provider

import (
	"context"
	"errors"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/filestore"
)

func (r *fileStoreResource) provenDeletePath(ctx context.Context, private privateReadWriter, target clusterTarget, id string,
	diags *diag.Diagnostics) (string, bool) {
	path, err := deleteRequestPath(k0rdent.NewDeleteFileStoreRequest(deleteRequestOrigin(r.meta.Endpoint), target.region, target.project, id,
		&k0rdent.DeleteFileStoreParams{}))
	if err != nil {
		addAPIError(diags, "delete the file store", nil, nil, err)
		return "", false
	}
	read := readNamed(fileStoreKind, r.reader(target, id), func(fs filestore.FileStore) (string, string) { return fs.Id, uidOf(fs.Uid) })
	create := newUnprovenCreateID(ctx, private, fileStoreKind, fileStoreResourceSuffix, id)
	if !provenForDelete(ctx, private, create, read, diags) {
		return "", false
	}
	return path, true
}

func (r *fileStoreResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State)
	defer recordOptIn(ctx, req.State, &resp.State, &resp.Diagnostics)
	var state fileStoreModel
	ctx, cancel, target, ok := r.ops().begin(ctx, scopedOperation{get: req.State.Get, limit: timeouts.Value.Delete}, &state, &resp.Diagnostics)
	if !ok {
		return
	}
	defer cancel()
	id := state.ID.ValueString()
	resp.Diagnostics.Append(restoreUID(ctx, state.UID.ValueString(), req.Private)...)
	path, proven := r.provenDeletePath(ctx, req.Private, target, id, &resp.Diagnostics)
	if !proven {
		return
	}
	ctx = watchDeleteAnswers(ctx, path)
	identity := deleteIdentity{id: id, uid: heldUID(ctx, req.Private)}
	if r.names().stops(ctx, req, &resp.Diagnostics) {
		return
	}
	done, ours := r.meta.startDelete(ctx, fileStoreStates.name, identity, req, resp)
	defer done()
	if !ours {
		return
	}
	guard, ok := checkDerivedDelete(ctx, r.meta, identity, req.Private, &resp.Diagnostics)
	if !ok {
		return
	}
	p := heldPin(ctx, req.Private, target, id, identity.uid)
	ctx = withPermit(ctx, func(ctx context.Context) error {
		return verifyLive(ctx, p, r.reader(target, id), allowDelete[filestore.FileStore])
	})
	r.deleteOwned(ctx, target, state, identity, resp)
	guard.confirm(derivedIDScope{target, fileStoreResourceSuffix}, &resp.Diagnostics)
}

func (r *fileStoreResource) deleteOwned(ctx context.Context, target clusterTarget, state fileStoreModel, identity deleteIdentity, resp *resource.DeleteResponse) {
	id := identity.id
	owned := fileStoreStates.deleteTarget(identity, r.reader(target, identity.id))
	live, err := r.awaitDeletable(ctx, owned)
	if err != nil {
		addDeleteError(&resp.Diagnostics, "The file store could not be deleted", err)
		return
	}
	if live == nil {
		return
	}
	if stateString(live.State) == fileStoreStates.deleting {
		tflog.Info(ctx, "the file store is already being deleted, so that delete is waited out rather than sent again",
			map[string]any{"file_store": id})
		fileStoreStates.reportDeleteWait(&resp.Diagnostics,
			fileStoreStates.awaitDeleteCurrent(ctx, r.meta.Wait, "the file store to finish deleting", owned.current))
		return
	}

	detached := consumersBlockDelete(*live)
	if detached {
		patched, proceed, ds := r.detachConsumers(ctx, target, owned, live.CapacityGiB, func() {
			warnOnUnlistedConsumers(ctx, state, *live, &resp.Diagnostics)
		})
		resp.Diagnostics.Append(ds...)
		if !proceed {
			return
		}
		record := func(fs filestore.FileStore) { recordFileStoreDetach(ctx, fs, state, &resp.State, &resp.Diagnostics) }
		if !r.waitForConsumerDetach(ctx, owned, patched, record, &resp.Diagnostics) {
			return
		}
	}

	gone, err := r.deleteOnceIdle(ctx, target, owned)
	if err != nil {
		if !reportFileStoreDelete(ctx, &resp.Diagnostics, err) && detached {
			addDetachedNote(id, &resp.Diagnostics)
		}
		return
	}
	if gone {
		return
	}

	err = fileStoreStates.awaitDeleteCurrent(ctx, r.meta.Wait, "the file store to finish deleting", owned.current)
	var another anotherObject
	if err == nil || errors.As(err, &another) {
		fileStoreStates.reportDeleteWait(&resp.Diagnostics, err)
		return
	}
	reportDeleteOutcome(ctx, &resp.Diagnostics, fileStoreStates.name, err, func() {
		fileStoreStates.reportDeleteWait(&resp.Diagnostics, err)
	})
}

// The platform checks consumers on an active store alone, and refuses a detach on a failed one.
func consumersBlockDelete(fs filestore.FileStore) bool {
	return stateString(fs.State) == string(k0rdent.FileStoreStateActive) && fs.HasConsumerGrants()
}

func reportFileStoreDelete(ctx context.Context, diags *diag.Diagnostics, err error) (dropped bool) {
	var another anotherObject
	if errors.As(err, &another) {
		return addDeleteError(diags, "Could not delete the file store", err)
	}
	reportDeleteAnswer(ctx, diags, fileStoreStates.name, err, func() {
		if deleteLeftUnanswered(err) {
			addUnansweredDelete(diags, fileStoreStates.name, err)
			return
		}
		dropped = addDeleteError(diags, "Could not delete the file store", err)
	})
	return dropped
}

func (r *fileStoreResource) deleteOnceIdle(ctx context.Context, target clusterTarget, owned deleteTarget[filestore.FileStore]) (bool, error) {
	var gone bool
	// Never `force=true`: it drops the record and leaves the backing data orphaned.
	err := awaitAdmitted(ctx, r.meta.Wait, "the file store to accept the delete",
		func(ctx context.Context) (*http.Response, []byte, error) {
			return owned.checkThenDelete(ctx, func(ctx context.Context) (*http.Response, []byte, error) {
				return sdkHTTPResult(managedWrite(ctx, func(ctx context.Context) (behavior.Response, error) {
					return r.meta.fileStoreScope().Client.DeleteFileStore(ctx, target.region, target.project, owned.identity.id,
						&k0rdent.DeleteFileStoreParams{})
				}))
			})
		},
		func(ctx context.Context, resp *http.Response, body []byte) (bool, *k0rdent.APIError, error) {
			switch {
			case isNotFound(resp, body):
				gone = true
				return true, nil, nil
			case resp != nil && resp.StatusCode < 300:
				return true, nil, nil
			}
			checked := k0rdent.CheckResponse(resp, body)
			if gatewayOrDrop(resp, nil) {
				return false, nil, unansweredDelete{checked}
			}
			var refusal *k0rdent.APIError
			if !errors.As(checked, &refusal) || !refusal.HasReason("CONFLICT_IN_USE") {
				return false, nil, checked
			}
			vanished, accepted, retry, err := checkFileStoreDeleteConflict(ctx, owned, checked, refusal)
			gone = gone || vanished
			return accepted, retry, err
		})
	switch {
	case errors.Is(err, errDeleteTargetGone):
		return true, nil
	case errors.Is(err, errDeleteUnderWay):
		return false, nil
	}
	return gone, err
}

func checkFileStoreDeleteConflict(ctx context.Context, owned deleteTarget[filestore.FileStore], checked error, refusal *k0rdent.APIError) (gone, accepted bool, retry *k0rdent.APIError, err error) {
	live, vanished, readErr := owned.current(ctx)
	switch {
	case vanished:
		return true, true, nil, nil
	case readErr != nil && owned.identity.uid != "":
		return false, false, nil, readErr
	case live == nil:
		return false, false, nil, checked
	case stateString(live.State) == fileStoreStates.deleting:
		return false, true, nil, nil
	case stateString(live.State) == string(k0rdent.FileStoreStateActive) && !live.HasConsumerGrants():
		return false, false, refusal, nil
	}
	return false, false, nil, checked
}

func (r *fileStoreResource) awaitDeletable(ctx context.Context, owned deleteTarget[filestore.FileStore]) (*filestore.FileStore, error) {
	var live *filestore.FileStore
	err := waitFor(ctx, r.meta.Wait, "the file store to settle before it is deleted", func(ctx context.Context) (bool, error) {
		var gone bool
		var err error
		live, gone, err = owned.current(ctx)
		if live == nil {
			return gone, err
		}
		return observedSettlement(fileStoreStates, *live).outcome != keepWaiting, nil
	})
	return live, err
}
