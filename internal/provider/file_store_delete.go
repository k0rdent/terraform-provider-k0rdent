package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"sort"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/filestore"
)

// The platform checks consumers on an active store alone, and refuses a detach on a failed one.
func consumersBlockDelete(fs filestore.FileStore) bool {
	return stateString(fs.State) == string(k0rdent.FileStoreStateActive) && fs.HasConsumerGrants()
}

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

func addDetachedNote(id string, diags *diag.Diagnostics) {
	diags.AddWarning("The file store's consumers were detached", redactDiagnosticText(fmt.Sprintf(
		"The destroy detached every consumer from %s before the step that failed, so they have "+
			"lost access to it, and state records that. Running the destroy again carries on from "+
			"here. Running `terraform apply` instead grants the configured consumers again.", id)))
}

func (r *fileStoreResource) deleteTarget(target clusterTarget, identity deleteIdentity) deleteTarget[filestore.FileStore] {
	return fileStoreStates.deleteTarget(identity, r.reader(target, identity.id))
}

func (r *fileStoreResource) deleteOnceIdle(ctx context.Context, target clusterTarget, owned deleteTarget[filestore.FileStore]) (bool, error) {
	var gone bool
	// Never `force=true`: it drops the record and leaves the backing data orphaned.
	err := awaitAdmitted(ctx, r.meta.Wait, "the file store to accept the delete",
		func(ctx context.Context) (*http.Response, []byte, error) {
			return owned.checkThenDelete(ctx, func(ctx context.Context) (*http.Response, []byte, error) {
				return sdkHTTPResult(r.meta.fileStoreScope().Client.DeleteFileStore(ctx, target.region, target.project, owned.identity.id,
					&k0rdent.DeleteFileStoreParams{}))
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
			live, vanished, readErr := owned.current(ctx)
			switch {
			case vanished:
				gone = true
				return true, nil, nil
			case readErr != nil && owned.identity.uid != "":
				return false, nil, readErr
			case live == nil:
				return false, nil, checked
			case stateString(live.State) == fileStoreStates.deleting:
				return true, nil, nil
			case stateString(live.State) == string(k0rdent.FileStoreStateActive) && !live.HasConsumerGrants():
				return false, refusal, nil
			}
			return false, nil, checked
		})
	switch {
	case errors.Is(err, errDeleteTargetGone):
		return true, nil
	case errors.Is(err, errDeleteUnderWay):
		return false, nil
	}
	return gone, err
}

func (r *fileStoreResource) awaitDeletable(ctx context.Context, owned deleteTarget[filestore.FileStore]) (*filestore.FileStore, error) {
	var live *filestore.FileStore
	err := waitFor(ctx, r.meta.Wait, "the file store to finish provisioning before it is deleted", func(ctx context.Context) (bool, error) {
		var gone bool
		var err error
		live, gone, err = owned.current(ctx)
		if live == nil {
			return gone, err
		}
		return stateString(live.State) != string(k0rdent.FileStoreStateCreating), nil
	})
	return live, err
}

type detachHooks struct {
	sending func()
	record  func(filestore.FileStore)
}

func (r *fileStoreResource) detachConsumers(ctx context.Context, target clusterTarget, owned deleteTarget[filestore.FileStore], capacity int64, hooks detachHooks, diags *diag.Diagnostics) bool {
	const action = "detach the file store's consumers before deleting it"
	// The contract wants an updatable field, so capacity goes unchanged. No etag: a stale one would refuse an approved destroy.
	id := owned.identity.id
	busy := newBusyRetry("updateFileStore", r.meta.Wait, dependsOn(fmt.Sprintf("the file store %q", id),
		owned.read, fileStoreStates.state, string(k0rdent.FileStoreStateCreating)))
	detached, answer, waitErr := sendSDKUntilSettled(ctx, busy, func(ctx context.Context) (filestore.FileStore, behavior.Response, error) {
		if err := owned.verify(ctx); err != nil {
			return filestore.FileStore{}, behavior.Response{}, err
		}
		if hooks.sending != nil {
			hooks.sending()
			hooks.sending = nil
		}
		return r.meta.fileStoreScope().Client.UpdateFileStore(owned.withConfirmation(ctx), target.region, target.project, id,
			k0rdent.FileStoreUpdateRequest{
				CapacityGiB: &capacity,
				Consumers:   &[]k0rdent.Consumer{},
			})
	})
	httpResp, raw, err := answer.result()
	var another anotherObject
	switch {
	case errors.Is(err, errDeleteTargetGone):
		return true
	case errors.As(err, &another):
		another.report(diags)
		return false
	case waitErr != nil:
		busy.report(diags, action, httpResp, raw, waitErr)
		return false
	case err != nil:
		addAPIError(diags, action, httpResp, raw, err)
		return false
	case isNotFound(httpResp, raw):
		return true
	case statusOf(httpResp) != http.StatusOK:
		addAPIError(diags, action, httpResp, raw, nil)
		addConcurrentEditHint(httpResp, raw, diags)
		return false
	}
	if hooks.record != nil {
		hooks.record(detached)
	}

	err = waitFor(ctx, r.meta.Wait, "the file store's consumers to be detached", func(ctx context.Context) (bool, error) {
		got, gone, readErr := owned.current(ctx)
		if got == nil {
			return gone, readErr
		}
		if hooks.record != nil {
			hooks.record(*got)
		}
		return got.ConsumersDetached(), nil
	})
	if err != nil {
		if !addDeleteError(diags, "The file store's consumers did not finish detaching before the delete", err) {
			addDetachedNote(id, diags)
		}
		return false
	}
	return true
}

func (r *fileStoreResource) waitForSettled(ctx context.Context, target clusterTarget, id, what string) error {
	return fileStoreStates.awaitSettled(ctx, r.meta.Wait, what, r.reader(target, id))
}

func (r *fileStoreResource) reader(target clusterTarget, id string) stateRead[filestore.FileStore] {
	return sdkHTTPReader(r.meta.fileStoreScope().Client.FileStoreReader(target.region, target.project, id))
}

func (r *fileStoreResource) refuseExisting(ctx context.Context, plan tfsdk.Plan, _ tfsdk.Config, diags *diag.Diagnostics) {
	found, ok := readPlanned(ctx, r.meta, plan, fileStoreKind, fileStoreResourceSuffix, func(target clusterTarget, id string) (string, bool, error) {
		got, _, _, err := r.reader(target, id)(ctx)
		if got == nil {
			return "", false, err
		}
		return stateString(got.State), true, nil
	})
	if ok {
		found.warnImport(diags, scopedImportID(found.target)(found.id))
	}
}

var fileStoreStates = stateKind[filestore.FileStore]{
	name:     fileStoreKind,
	resource: fileStoreResourceSuffix,
	uid:      func(fs filestore.FileStore) string { return uidOf(fs.Uid) },
	deleting: string(k0rdent.FileStoreStateDeleting),
	state: func(fs filestore.FileStore) (string, bool) {
		state := stateString(fs.State)
		return state, state != ""
	},
	detail: func(fs filestore.FileStore) string {
		return stateDetail(fs.StateMessage, stateString(fs.StateReason))
	},
	ready: fileStoreApplied,
	settle: stateTable{
		missing: stateRule{verdict: unrecognised},
		states: map[string]stateRule{
			string(k0rdent.FileStoreStateActive):   {verdict: settledOnceReady},
			string(k0rdent.FileStoreStateCreating): {verdict: keepWaiting},
			string(k0rdent.FileStoreStateFailed):   {verdict: failsTerminally, detail: true},
			string(k0rdent.FileStoreStateDeleting): {
				verdict: failsTerminally, detail: true,
				says: "the platform reports %s as %s, so it is being torn down and will not become active",
			},
		},
	},
	delete: stateTable{
		missing: stateRule{verdict: unrecognised},
		states: map[string]stateRule{
			string(k0rdent.FileStoreStateDeleting): {verdict: keepWaiting},
			string(k0rdent.FileStoreStateFailed):   {verdict: failsTerminally, detail: true},
			string(k0rdent.FileStoreStateActive):   {verdict: failsTerminally, says: afterDelete},
			string(k0rdent.FileStoreStateCreating): {verdict: failsTerminally, says: afterDelete},
		},
	},
}

func fileStoreApplied(fs filestore.FileStore) (bool, error) {
	if fs.LastChangeFailed() {
		return false, fmt.Errorf("a change to the file store failed, and the store stays active%s",
			stateDetail(fs.StateMessage, stateString(fs.StateReason)))
	}
	return fs.ConsumersSettled(), nil
}

func addConcurrentEditHint(resp *http.Response, body []byte, diags *diag.Diagnostics) {
	var apiErr *k0rdent.APIError
	if !errors.As(k0rdent.CheckResponse(resp, body), &apiErr) {
		return
	}
	if !apiErr.HasReason("CONFLICT_VERSION") {
		return
	}
	diags.AddWarning(
		"The file store was changed by something else",
		"The update carried the revision this provider last read and the platform has a newer "+
			"one, so the change was refused rather than clobbering whatever else wrote to the "+
			"store. Run `terraform refresh`, check what changed, then apply again.",
	)
}

func fileStoreConsumersFrom(ctx context.Context, store filestore.FileStore, prior types.Map, diags *diag.Diagnostics) types.Map {
	grants := make(map[string]fileStoreConsumerModel)
	for grant := range store.ConsumerGrants() {
		grants[grant.Ref] = fileStoreConsumerFrom(grant)
	}
	// The API answers an empty list for omitted and empty input alike, so a null stays null.
	if len(grants) == 0 && prior.IsNull() {
		return types.MapNull(fileStoreConsumerType())
	}
	out, d := types.MapValueFrom(ctx, fileStoreConsumerType(), grants)
	diags.Append(d...)
	return out
}

func fileStoreConsumerFrom(c filestore.ConsumerGrant) fileStoreConsumerModel {
	out := fileStoreConsumerModel{
		Type:        types.StringValue(string(c.Type)),
		AccessLevel: types.StringValue(string(c.AccessLevel)),
		MountPath:   stringOrNull(c.MountPath),
	}
	if c.Network != nil {
		out.Network = &fileStoreConsumerNetworkModel{
			Type:       types.StringValue(string(c.Network.Type)),
			MacAddress: stringOrNull(c.Network.MacAddress),
			GUID:       stringOrNull(c.Network.Guid),
		}
	}
	return out
}

func fileStoreConsumerStateFrom(ctx context.Context, status filestore.ConsumerStatus, diags *diag.Diagnostics) fileStoreConsumerStatusModel {
	addresses, d := stringSetOrNull(ctx, status.ResolvedAddresses)
	diags.Append(d...)
	return fileStoreConsumerStatusModel{
		State:             enumOrNull(status.State),
		StateReason:       enumOrNull(status.Reason()),
		ResolvedAddresses: addresses,
	}
}

func fileStoreExportFrom(export k0rdent.ExportLocation) fileStoreExportLocationModel {
	return fileStoreExportLocationModel{
		Path:      stringOrNull(export.Path),
		Server:    stringOrNull(export.Server),
		Protocol:  enumOrNull(export.Protocol),
		Options:   stringOrNull(export.Options),
		Preferred: boolOrNull(export.Preferred),
		AdminOnly: boolOrNull(export.AdminOnly),
	}
}

func grantableIPv4(ref string) bool {
	addr, err := netip.ParseAddr(ref)
	if err != nil || !addr.Is4() {
		return false
	}
	return !addr.IsUnspecified() && !addr.IsLoopback() && !addr.IsMulticast() &&
		!addr.IsLinkLocalUnicast() && addr != netip.AddrFrom4([4]byte{255, 255, 255, 255})
}

func (m fileStoreModel) scoped() scopedFields {
	return scopedFields{m.Region, m.Project, m.ID.ValueString(), m.uid, m.State, m.Timeouts}
}

type grantChange struct {
	report     grantReport
	refusals   refusedResends
	drifted    []string
	changed    bool
	configured []string
}

func planGrantChange(ctx context.Context, plan, state fileStoreModel, private privateState, diags *diag.Diagnostics) (grantChange, bool) {
	g := grantChange{
		report:     grantReportOf(ctx, state.ConsumerStatus, diags),
		refusals:   readRefused(ctx, private),
		changed:    !plan.Consumers.Equal(state.Consumers),
		configured: configuredRefs(plan.Consumers),
	}
	verdicts := judgeGrants(g.report, g.configured, g.refusals)
	if refusal := verdicts.ungrantableErrors(); refusal.HasError() {
		diags.Append(refusal...)
		return g, false
	}
	g.drifted = verdicts.resend
	return g, true
}

func (g grantChange) sends() bool { return g.changed || len(g.drifted) > 0 }

func (g grantChange) driftOnly() bool { return !g.changed && len(g.drifted) > 0 }

type fileStorePatch struct {
	target      clusterTarget
	id          string
	body        k0rdent.FileStoreUpdateRequest
	grants      grantChange
	restChanged bool
	prior       fileStoreModel
	private     privateWriter
	watch       *filestore.StoreWatch
}

func (p *fileStorePatch) grantsStillAllowed(ctx context.Context, diags *diag.Diagnostics) bool {
	live, d := readObject(ctx, fileStoreKind, sdkHTTPReader(p.watch.Read))
	diags.Append(d...)
	if diags.HasError() {
		return false
	}
	diags.Append(grantsRefusedBy(live, p.grants.configured)...)
	return !diags.HasError()
}

var errGrantsRefused = errors.New("a consumer group can no longer be granted")

func grantsRefusedBy(store *filestore.FileStore, configured []string) diag.Diagnostics {
	if store == nil || len(configured) == 0 {
		return nil
	}
	return ungrantableGroupErrors(store.ConsumerStatus.UngrantableGroups(configured))
}

func (r *fileStoreResource) patchWithoutResend(ctx context.Context, p fileStorePatch, refused sdkHTTPAnswer, diags *diag.Diagnostics) bool {
	if p.restChanged {
		p.body.Consumers = nil
		_, exchange, err := r.meta.fileStoreScope().Client.UpdateFileStore(ctx, p.target.region, p.target.project, p.id, p.body)
		if !updateAccepted(sdkAnswer(exchange, err), diags) {
			return false
		}
	}
	g := p.grants
	g.refusals.remember(g.report, g.drifted)
	diags.Append(writeRefused(ctx, p.private, g.refusals)...)
	diags.Append(refusedResendWarning(g.drifted, refusalMessage(refused.response, refused.body))...)
	return p.restChanged
}

func updateAccepted(answer sdkHTTPAnswer, diags *diag.Diagnostics) bool {
	httpResp, respBody, err := answer.result()
	if err == nil && statusOf(httpResp) == http.StatusOK {
		return true
	}
	addAPIError(diags, "update the file store", httpResp, respBody, err)
	addConcurrentEditHint(httpResp, respBody, diags)
	return false
}

const fileStoreKind = "file store"

var (
	_ resource.Resource                   = (*fileStoreResource)(nil)
	_ resource.ResourceWithConfigure      = (*fileStoreResource)(nil)
	_ resource.ResourceWithImportState    = (*fileStoreResource)(nil)
	_ resource.ResourceWithIdentity       = (*fileStoreResource)(nil)
	_ resource.ResourceWithModifyPlan     = (*fileStoreResource)(nil)
	_ resource.ResourceWithValidateConfig = (*fileStoreResource)(nil)
	_ resource.ResourceWithUpgradeState   = (*fileStoreResource)(nil)
)

type fileStoreResource struct {
	meta *Meta
	scopedResource[fileStoreModel, filestore.FileStore]
}

func (m fileStoreModel) metadata() tenantMetadata {
	return tenantMetadata{
		DisplayName: m.DisplayName,
		Description: m.Description,
	}
}

func fileStoreConsumerType() attr.Type {
	return types.ObjectType{AttrTypes: map[string]attr.Type{
		"type":         types.StringType,
		"access_level": types.StringType,
		"mount_path":   types.StringType,
		nameNetwork: types.ObjectType{AttrTypes: map[string]attr.Type{
			"type":         types.StringType,
			nameMACAddress: types.StringType,
			"guid":         types.StringType,
		}},
	}}
}
