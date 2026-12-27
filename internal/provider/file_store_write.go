package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/filestore"
)

func (r *fileStoreResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State)
	var state fileStoreModel
	ctx, cancel, target, ok := beginScoped(ctx, req.State.Get, timeouts.Value.Delete, &resp.Diagnostics, r.meta, fileStoreStates, &state)
	if !ok {
		return
	}
	defer cancel()
	id := state.ID.ValueString()
	path, err := deleteRequestPath(k0rdent.NewDeleteFileStoreRequest(deleteRequestOrigin(r.meta.Endpoint), target.region, target.project, id,
		&k0rdent.DeleteFileStoreParams{}))
	if err != nil {
		addAPIError(&resp.Diagnostics, "delete the file store", nil, nil, err)
		return
	}
	ctx = watchDeleteAnswers(ctx, path)
	owned := r.deleteTarget(target, deleteIdentity{id: id, uid: heldUID(ctx, req.Private)})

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
		hooks := detachHooks{
			sending: func() { warnOnUnlistedConsumers(ctx, state, *live, &resp.Diagnostics) },
			record:  func(fs filestore.FileStore) { recordFileStoreDetach(ctx, fs, state, &resp.State, &resp.Diagnostics) },
		}
		if !r.detachConsumers(ctx, target, owned, live.CapacityGiB, hooks, &resp.Diagnostics) {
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

func recordDetach(ctx context.Context, fs k0rdent.FileStore, prior fileStoreModel, st *tfsdk.State, diags *diag.Diagnostics) {
	recordFileStoreDetach(ctx, filestore.FromWire(fs), prior, st, diags)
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

func (r *fileStoreResource) read(ctx context.Context, target clusterTarget, id string, prior fileStoreModel) (fileStoreModel, bool, diag.Diagnostics) {
	got, diags := readObject(ctx, fileStoreKind, r.reader(target, id))
	if got == nil {
		return fileStoreModel{}, false, diags
	}
	out, d := fileStoreState(ctx, *got, prior)
	diags.Append(d...)
	out.uid = uidOf(got.Uid)
	return out, true, diags
}

func fileStoreSummaryFrom(ctx context.Context, fs filestore.FileStore, diags *diag.Diagnostics) fileStoreModel {
	out := fileStoreModel{
		ShareType:   types.StringValue(fs.ShareType),
		CapacityGiB: types.Int64Value(fs.CapacityGiB),
		State:       enumOrNull(fs.State),
		SelfLink:    stringOrNull(fs.SelfLink),
	}
	out.ExportLocations, out.PreferredExport = fileStoreExportsFrom(ctx, fs, diags)
	return out
}

func fileStoreStateFrom(ctx context.Context, fs k0rdent.FileStore, prior fileStoreModel) (fileStoreModel, diag.Diagnostics) {
	return fileStoreState(ctx, filestore.FromWire(fs), prior)
}

func fileStoreState(ctx context.Context, fs filestore.FileStore, prior fileStoreModel) (fileStoreModel, diag.Diagnostics) {
	var diags diag.Diagnostics
	md := prior.metadata().read(metadataAnswer{DisplayName: fs.DisplayName, Description: fs.Description})
	consumers := fileStoreConsumersFrom(ctx, fs, prior.Consumers, &diags)
	statuses := fileStoreStatusesFrom(ctx, fs.ConsumerStatus, &diags)
	out := fileStoreSummaryFrom(ctx, fs, &diags)
	out.ID = types.StringValue(fs.Id)
	out.Region = prior.Region
	out.Project = prior.Project
	out.Timeouts = prior.Timeouts
	out.DisplayName = md.DisplayName
	out.Description = md.Description
	out.Etag = stringOrNull(fs.Etag)
	out.Consumers = consumers
	out.ConsumerStatus = statuses
	return out, diags
}

func fileStoreStatusesFrom(ctx context.Context, observed filestore.ConsumerStatuses, diags *diag.Diagnostics) types.Map {
	statuses := make(map[string]fileStoreConsumerStatusModel)
	for ref, status := range observed.ByRef() {
		statuses[ref] = fileStoreConsumerStateFrom(ctx, status, diags)
	}
	out, d := types.MapValueFrom(ctx, fileStoreConsumerStatusType(), statuses)
	diags.Append(d...)
	return out
}

func fileStoreExportsFrom(ctx context.Context, store filestore.FileStore, diags *diag.Diagnostics) (types.List, types.Object) {
	exports, tenant := store.Exports()
	locations := make([]fileStoreExportLocationModel, 0, len(exports))
	for _, export := range exports {
		locations = append(locations, fileStoreExportFrom(export))
	}
	out, d := types.ListValueFrom(ctx, fileStoreExportLocationType(), locations)
	diags.Append(d...)
	preferred, d := fileStorePreferredExport(tenant)
	diags.Append(d...)
	return out, preferred
}

func fileStorePreferredExport(export *k0rdent.ExportLocation) (types.Object, diag.Diagnostics) {
	attributes := preferredExportType().AttrTypes
	if export == nil {
		return types.ObjectNull(attributes), nil
	}
	location := fileStoreExportFrom(*export)
	return types.ObjectValue(attributes, map[string]attr.Value{
		"path": location.Path, nameServer: location.Server, nameProtocol: location.Protocol, nameOptions: location.Options,
	})
}

func (r *fileStoreResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	defer guardPlan(ctx, r, fileStoreTenantState, req, resp)
	modifyScopePlan(ctx, r.meta, req, resp)
	if resp.Diagnostics.HasError() {
		return
	}

	if req.State.Raw.IsNull() {
		return
	}
	if req.Plan.Raw.IsNull() {
		var prior fileStoreModel
		if diags := req.State.Get(ctx, &prior); !diags.HasError() {
			warnOnDestroyingABoundStore(ctx, prior, &resp.Diagnostics)
		}
		return
	}
	planResume(ctx, req, resp)

	var plan, state fileStoreModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	replacing := len(resp.RequiresReplace) > 0 || !plan.ShareType.Equal(state.ShareType) ||
		(!plan.ID.IsUnknown() && !plan.ID.Equal(state.ID))
	if replacing {
		warnOnDestroyingABoundStore(ctx, state, &resp.Diagnostics)
	} else if lowered(state.CapacityGiB, plan.CapacityGiB) {
		resp.Diagnostics.AddAttributeError(path.Root(nameCapacityGiB),
			"A file store cannot be shrunk",
			fmt.Sprintf("`capacity_gib` goes from %d to %d. Capacity is expand-only: shrinking a "+
				"filesystem that already holds data is not a safe online operation, so the "+
				"platform refuses it.\n\nReleasing capacity means provisioning a smaller store "+
				"and migrating the data. Terraform will not do that for you, and this resource "+
				"deliberately does not replace the store on a shrink, because that would destroy "+
				"the data it holds.",
				state.CapacityGiB.ValueInt64(), plan.CapacityGiB.ValueInt64()))
		return
	}

	verdicts := judgeGrants(grantReportOf(ctx, state.ConsumerStatus, &resp.Diagnostics),
		configuredRefs(plan.Consumers), readRefused(ctx, req.Private))
	resp.Diagnostics.Append(verdicts.planDiagnostics(replacing)...)
	// An unknown `consumer_status` makes the plan an update, so the apply refuses it.
	if len(verdicts.ungrantable) > 0 {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("consumer_status"),
			types.MapUnknown(fileStoreConsumerStatusType()))...)
		return
	}

	if len(verdicts.resend) > 0 {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("etag"), types.StringUnknown())...)
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("consumer_status"),
			types.MapUnknown(fileStoreConsumerStatusType()))...)
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("export_locations"),
			types.ListUnknown(fileStoreExportLocationType()))...)
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("preferred_export_location"),
			types.ObjectUnknown(preferredExportType().AttrTypes))...)
	} else if sameButOptIn(req.Plan.Raw, req.State.Raw) {
		return
	}
	// After the re-send above, so it sees that as a change.
	planSettledState(ctx, fileStoreStates.settle, req, resp)
}

func (r *fileStoreResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	defer recordOptIn(ctx, req.Plan, &resp.State, &resp.Diagnostics)
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State)
	var plan fileStoreModel
	ctx, cancel, target, ok := beginScoped(ctx, req.Plan.Get, timeouts.Value.Create, &resp.Diagnostics, r.meta, fileStoreStates, &plan)
	if !ok {
		return
	}
	defer cancel()

	key, ok := checkedCreateKey(plan.ID, false, fileStoreKind, &resp.Diagnostics)
	if !ok {
		return
	}
	body := k0rdent.FileStoreCreateRequest{
		Id:          &key.id,
		ShareType:   plan.ShareType.ValueString(),
		CapacityGiB: plan.CapacityGiB.ValueInt64(),
		Consumers:   plannedConsumers(consumersOf(ctx, plan.Consumers, &resp.Diagnostics)).Optional(),
	}
	md, diags := plan.metadata().create(ctx)
	resp.Diagnostics.Append(diags...)
	body.DisplayName, body.Description = md.DisplayName, md.Description

	create := convergingCreate{
		key: key, kind: fileStoreKind, what: "create the file store",
		resourceName: ResourceName(fileStoreResourceSuffix),
		importID:     scopedImportID(target),
		send: func(ctx context.Context) createAnswer {
			store, answer, err := r.meta.fileStoreScope().Client.CreateFileStore(ctx, target.region, target.project, body)
			if filestore.IsWriteScopeMismatch(err) {
				return createAnswer{rejected: err}
			}
			response, raw, err := sdkHTTPResult(answer, err)
			return createAnswer{id: store.Id, uid: uidOf(store.Uid), resp: response, body: raw, err: err}
		},
		lookup: func(ctx context.Context, id string) createLookup {
			return lookupCreate(ctx, r.reader(target, id), func(found *filestore.FileStore) (string, string) {
				return "", uidOf(found.Uid)
			})
		},
		timeoutID: timeoutMetadataID("fileStoreId"),
	}
	state, ok := createFinish[fileStoreModel]{
		operation: "createFileStore", target: target,
		wait: func(ctx context.Context, id string) error {
			return r.waitForSettled(ctx, target, id, "the file store to finish provisioning")
		},
		read: func(ctx context.Context, id string) (fileStoreModel, bool, diag.Diagnostics) {
			return r.read(ctx, target, id, plan)
		},
	}.run(ctx, create, req.Plan, &resp.State, resp.Private, &resp.Diagnostics)
	if !ok {
		return
	}
	warnOnConsumerFailures(ctx, state, &resp.Diagnostics)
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

func (r *fileStoreResource) ops() scopedOps[fileStoreModel, filestore.FileStore] {
	return scopedOps[fileStoreModel, filestore.FileStore]{
		meta: r.meta, states: fileStoreStates,
		reader: func(t clusterTarget, at fileStoreModel) stateRead[filestore.FileStore] {
			return r.reader(t, at.ID.ValueString())
		},
		read: func(ctx context.Context, t clusterTarget, at, prior fileStoreModel) (fileStoreModel, bool, diag.Diagnostics) {
			return r.read(ctx, t, at.ID.ValueString(), prior)
		},
	}
}

func (r *fileStoreResource) patch(ctx context.Context, p fileStorePatch, diags *diag.Diagnostics) bool {
	answer, sent := r.sendUpdate(ctx, &p, diags)
	if !sent {
		return false
	}
	if p.grants.driftOnly() && answer.err == nil && statusOf(answer.response) == http.StatusUnprocessableEntity {
		return r.patchWithoutResend(ctx, p, answer, diags)
	}
	if len(p.grants.drifted) > 0 {
		p.grants.refusals.forget(p.grants.drifted)
		diags.Append(writeRefused(ctx, p.private, p.grants.refusals)...)
	}
	return updateAccepted(answer, diags)
}

func (r *fileStoreResource) sendUpdate(ctx context.Context, patch *fileStorePatch, diags *diag.Diagnostics) (sdkHTTPAnswer, bool) {
	var last *filestore.FileStore
	read := sdkHTTPReader(patch.watch.Read)
	self := dependsOn(fmt.Sprintf("the file store %q", patch.id),
		func(ctx context.Context) (*filestore.FileStore, *http.Response, []byte, error) {
			fs, resp, raw, err := read(ctx)
			if err == nil && fs != nil {
				last = fs
			}
			return fs, resp, raw, err
		},
		fileStoreStates.state, string(k0rdent.FileStoreStateCreating))
	busy := newBusyRetry("updateFileStore", r.meta.Wait, self)

	var answer sdkHTTPAnswer
	body := &patch.body
	resend, refused := false, false
	waitErr := busy.sendUntilSettled(ctx, func(ctx context.Context) (*http.Response, []byte, error) {
		if resend {
			if refusal := grantsRefusedBy(last, patch.grants.configured); body.Consumers != nil && refusal.HasError() {
				diags.Append(refusal...)
				refused = true
				return nil, nil, errGrantsRefused
			}
			body.Etag = etagAfterWait(ctx, last, patch.prior, body.Etag)
		}
		resend, last = true, nil
		_, exchange, err := r.meta.fileStoreScope().Client.UpdateFileStore(ctx, patch.target.region, patch.target.project, patch.id, *body)
		answer = sdkAnswer(exchange, err)
		return answer.result()
	})
	if waitErr != nil {
		busy.report(diags, "update the file store", answer.response, answer.body, waitErr)
		return sdkHTTPAnswer{}, false
	}
	if err := patch.watch.IdentityError(); err != nil {
		addTypedAPIError(diags, "read the file store", err)
		return sdkHTTPAnswer{}, false
	}
	return answer, !refused
}

func etagAfterWait(ctx context.Context, fresh *filestore.FileStore, prior fileStoreModel, sent *string) *string {
	if fresh == nil || fresh.Etag == nil || sent == nil {
		return sent
	}
	var diags diag.Diagnostics
	consumers := fileStoreConsumersFrom(ctx, *fresh, prior.Consumers, &diags)
	if diags.HasError() {
		return sent
	}
	if !answeredString(fresh.DisplayName, prior.DisplayName).Equal(prior.DisplayName) ||
		!answeredString(fresh.Description, prior.Description).Equal(prior.Description) ||
		!types.Int64Value(fresh.CapacityGiB).Equal(prior.CapacityGiB) || !consumers.Equal(prior.Consumers) {
		tflog.Info(ctx, "the file store changed while the update waited for it, so the update keeps the "+
			"etag state holds and the platform can refuse it as a concurrent edit", map[string]any{nameStore: fresh.Id})
		return sent
	}
	return fresh.Etag
}

func consumersOf(ctx context.Context, m types.Map, diags *diag.Diagnostics) []keyedConsumer {
	if m.IsNull() || m.IsUnknown() {
		return nil
	}
	elems := m.Elements()
	refs := make([]string, 0, len(elems))
	for ref := range elems {
		refs = append(refs, ref)
	}
	sort.Strings(refs)
	out := make([]keyedConsumer, 0, len(refs))
	for _, ref := range refs {
		obj, ok := elems[ref].(types.Object)
		if !ok || obj.IsNull() || obj.IsUnknown() || obj.Attributes()[nameNetwork].IsUnknown() {
			continue
		}
		c := keyedConsumer{ref: ref}
		diags.Append(obj.As(ctx, &c.fileStoreConsumerModel, basetypes.ObjectAsOptions{})...)
		out = append(out, c)
	}
	return out
}

func fileStoreConsumerStatusType() attr.Type {
	return types.ObjectType{AttrTypes: map[string]attr.Type{
		nameState:             types.StringType,
		nameStateReason:       types.StringType,
		nameResolvedAddresses: types.SetType{ElemType: types.StringType},
	}}
}

func preferredExportType() types.ObjectType {
	return types.ObjectType{AttrTypes: map[string]attr.Type{
		"path":       types.StringType,
		nameServer:   types.StringType,
		nameProtocol: types.StringType,
		nameOptions:  types.StringType,
	}}
}

func fileStoreExportLocationType() attr.Type {
	return types.ObjectType{AttrTypes: map[string]attr.Type{
		"path":        types.StringType,
		nameServer:    types.StringType,
		nameProtocol:  types.StringType,
		nameOptions:   types.StringType,
		namePreferred: types.BoolType,
		nameAdminOnly: types.BoolType,
	}}
}
