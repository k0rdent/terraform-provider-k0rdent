package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/filestore"
)

func warnOnUnlistedConsumers(ctx context.Context, state fileStoreModel, fs filestore.FileStore, diags *diag.Diagnostics) {
	var unlisted []string
	known := state.Consumers.Elements()
	for c := range fs.ConsumerGrants() {
		if _, ok := known[c.Ref]; !ok {
			unlisted = append(unlisted, c.Ref)
		}
	}
	if len(unlisted) == 0 {
		return
	}
	sort.Strings(unlisted)
	tflog.Info(ctx, "detaching consumers state did not list", map[string]any{nameStore: state.ID.ValueString()})
	diags.AddWarning("Detaching consumers this configuration did not list", redactDiagnosticText(fmt.Sprintf(
		"The platform lists consumers on %s that state did not, so the plan could not name them. "+
			"They lose access to the store along with the rest:\n\n  %s",
		state.ID.ValueString(), strings.Join(unlisted, "\n  "))))
}

// It only warns: an error would fail a destroy whose DELETE then goes through.
func recordFileStoreDetach(ctx context.Context, fs filestore.FileStore, prior fileStoreModel, st *tfsdk.State, diags *diag.Diagnostics) {
	next, d := fileStoreState(ctx, fs, prior)
	if !d.HasError() {
		d.Append(st.Set(ctx, &next)...)
	}
	if !d.HasError() {
		diags.Append(d...)
		return
	}
	var reasons []string
	for _, e := range d.Errors() {
		reasons = append(reasons, e.Summary()+": "+e.Detail())
	}
	tflog.Warn(ctx, "could not record the file store's detach in state", map[string]any{nameStore: fs.Id})
	diags.AddWarning("Could not record the detach in state", redactDiagnosticText(fmt.Sprintf(
		"The platform accepted the detach of every consumer from %s, but writing that to state "+
			"failed, so if the destroy stops before the store is gone, state may still list them. "+
			"The destroy carries on.\n\n%s", fs.Id, strings.Join(reasons, "\n"))))
}

func addDetachedNote(id string, diags *diag.Diagnostics) {
	diags.AddWarning("The file store's consumers were detached", redactDiagnosticText(fmt.Sprintf(
		"The destroy detached every consumer from %s before the step that failed, so they have "+
			"lost access to it, and state records that. Running the destroy again carries on from "+
			"here. Running `terraform apply` instead grants the configured consumers again.", id)))
}

// detachConsumers sends the detach. A nil observation with proceed set means
// the store disappeared and there is no detach to record or wait for.
func (r *fileStoreResource) detachConsumers(ctx context.Context, target clusterTarget, owned deleteTarget[filestore.FileStore], capacity int64, sending func()) (*filestore.FileStore, bool, diag.Diagnostics) {
	var diags diag.Diagnostics
	const action = "detach the file store's consumers before deleting it"
	// The contract wants an updatable field, so capacity goes unchanged. No etag: a stale one would refuse an approved destroy.
	id := owned.identity.id
	pin := &objectPin{target: target, id: id, uid: owned.identity.uid}
	ctx = withPermit(ctx, func(ctx context.Context) error {
		return verifyLive(ctx, pin, owned.read, settledStore)
	})
	busy := newBusyRetry(operationUpdateFileStore, r.meta.Wait, dependsOn(fmt.Sprintf("the file store %q", id),
		owned.read, fileStoreStates.state, string(k0rdent.FileStoreStateCreating)))
	detached, answer, waitErr := sendSDKUntilSettled(ctx, busy, func(ctx context.Context) (filestore.FileStore, behavior.Response, error) {
		if err := owned.verify(ctx); err != nil {
			return filestore.FileStore{}, behavior.Response{}, err
		}
		if sending != nil {
			sending()
			sending = nil
		}
		return managedExchange(ctx, func(ctx context.Context) (filestore.FileStore, behavior.Response, error) {
			return r.meta.fileStoreScope().Client.UpdateFileStore(owned.withConfirmation(ctx), target.region, target.project, id,
				k0rdent.FileStoreUpdateRequest{
					CapacityGiB: &capacity,
					Consumers:   &[]k0rdent.Consumer{},
				})
		})
	})
	httpResp, raw, err := answer.result()
	var another anotherObject
	switch {
	case errors.Is(err, errDeleteTargetGone):
		return nil, true, diags
	case errors.As(err, &another):
		another.report(&diags)
	case waitErr != nil:
		busy.report(&diags, action, httpResp, raw, waitErr)
	case err != nil:
		addAPIError(&diags, action, httpResp, raw, err)
	case isNotFound(httpResp, raw):
		return nil, true, diags
	case statusOf(httpResp) != http.StatusOK:
		addAPIError(&diags, action, httpResp, raw, nil)
		addConcurrentEditHint(httpResp, raw, &diags)
	default:
		return &detached, true, diags
	}
	return nil, false, diags
}

func (r *fileStoreResource) waitForConsumerDetach(ctx context.Context, owned deleteTarget[filestore.FileStore], patched *filestore.FileStore, record func(filestore.FileStore), diags *diag.Diagnostics) bool {
	if patched == nil {
		return true
	}
	record(*patched)
	err := waitFor(ctx, r.meta.Wait, "the file store's consumers to be detached", func(ctx context.Context) (bool, error) {
		got, gone, readErr := owned.current(ctx)
		if got == nil {
			return gone, readErr
		}
		record(*got)
		if !got.ConsumersDetached() && got.ChangeStopped() {
			return false, platformRefusal{"the platform couldn't revoke every consumer" + unsettledGrants(*got)}
		}
		return got.ConsumersDetached(), nil
	})
	if err != nil {
		if !addDeleteError(diags, "The file store's consumers did not finish detaching before the delete", err) {
			addDetachedNote(owned.identity.id, diags)
		}
		return false
	}
	return true
}
