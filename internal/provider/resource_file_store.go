package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/filestore"
)

const (
	fileStoreKind         = "file store"
	fileStoreProvisioning = "the file store to finish provisioning"
)

var (
	_ resource.Resource                   = (*fileStoreResource)(nil)
	_ resource.ResourceWithConfigure      = (*fileStoreResource)(nil)
	_ resource.ResourceWithImportState    = (*fileStoreResource)(nil)
	_ resource.ResourceWithIdentity       = (*fileStoreResource)(nil)
	_ resource.ResourceWithModifyPlan     = (*fileStoreResource)(nil)
	_ resource.ResourceWithValidateConfig = (*fileStoreResource)(nil)
	_ resource.ResourceWithUpgradeState   = (*fileStoreResource)(nil)
)

func newFileStoreResource() resource.Resource {
	r := &fileStoreResource{}
	r.kind = r.ops
	return r
}

type fileStoreResource struct {
	resourceConfig
	scopedResource[fileStoreModel, filestore.FileStore]
}

func (m fileStoreModel) metadata() tenantMetadata {
	return textMetadata(m.DisplayName, m.Description)
}

func (r *fileStoreResource) createScoped(ctx context.Context, target clusterTarget, plan fileStoreModel, req resource.CreateRequest, resp *resource.CreateResponse) {
	key, ok := scopedCreateKey(ctx, req.Config, plan.ID, scopedCreateTarget{meta: r.meta, target: target, resourceType: fileStoreResourceSuffix}, &resp.Diagnostics)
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
	create.requireImport = true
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
			// A generated ID is the store's only proof, so the body must name that ID.
			return namedCreateLookup(found.Id, uidOf(found.Uid))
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
	state, ok := finish.run(ctx, create, createRecordingOf(req, resp))
	if !ok {
		resp.Diagnostics.Append(markUnprovenCreate(ctx, resp.State, resp.Private, create.importID)...)
		return
	}
	warnOnConsumerFailures(ctx, state, &resp.Diagnostics)
}

func (r *fileStoreResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	state, kept := r.ops().Read(ctx, req, resp)
	if kept {
		resp.Diagnostics.Append(recordStoppedChange(ctx, resp.Private, state)...)
	}
}

type fileStoreOps = scopedOps[fileStoreModel, filestore.FileStore]

func (r *fileStoreResource) ops() fileStoreOps {
	return fileStoreOps{
		meta: r.meta, states: fileStoreStates, provisioning: fileStoreProvisioning,
		reader: func(t clusterTarget, at fileStoreModel) stateRead[filestore.FileStore] {
			return r.reader(t, at.ID.ValueString())
		},
		takesUpdate: filestore.FileStore.ChangeStopped,
		read: func(ctx context.Context, t clusterTarget, at, prior fileStoreModel) (fileStoreModel, bool, diag.Diagnostics) {
			return r.read(ctx, t, at.ID.ValueString(), prior)
		},
		afterCreateRead: func(ctx context.Context, _ clusterTarget, got fileStoreModel) diag.Diagnostics {
			var diags diag.Diagnostics
			warnOnConsumerFailures(ctx, got, &diags)
			return diags
		},
	}
}

func (m fileStoreModel) scoped() scopedFields {
	return scopedFields{m.Region, m.Project, m.ID.ValueString(), m.UID.ValueString(), m.State, m.Timeouts, m.settlement, "", ""}
}

func (r *fileStoreResource) read(ctx context.Context, target clusterTarget, id string, prior fileStoreModel) (fileStoreModel, bool, diag.Diagnostics) {
	got, diags := readObject(ctx, fileStoreKind, r.reader(target, id))
	if got == nil {
		return fileStoreModel{}, false, diags
	}
	out, d := projectFileStore(ctx, *got, prior)
	diags.Append(d...)
	return out, true, diags
}

func projectFileStore(ctx context.Context, got filestore.FileStore, prior fileStoreModel) (fileStoreModel, diag.Diagnostics) {
	out, diags := fileStoreState(ctx, got, prior)
	out.settlement = observedSettlement(fileStoreStates, got)
	out.undelivered = got.Undelivered()
	out.UID = uidValue(got.Uid)
	return out, diags
}

func (r *fileStoreResource) waitForSettled(ctx context.Context, target clusterTarget, id, what string, held *heldAnswer[filestore.FileStore]) error {
	return fileStoreStates.awaitSettled(ctx, r.meta.Wait, what, held.through(r.reader(target, id)))
}

func (r *fileStoreResource) reader(target clusterTarget, id string) stateRead[filestore.FileStore] {
	return checkedRead(target, id, sdkHTTPReader(r.meta.fileStoreScope().Client.FileStoreReader(target.region, target.project, id)))
}

func (r *fileStoreResource) refuseExisting(ctx context.Context, plan tfsdk.Plan, config tfsdk.Config, diags *diag.Diagnostics) {
	found, ok := readPlanned(ctx, r.meta, plan, fileStoreKind, fileStoreResourceSuffix, func(target clusterTarget, id string) (string, bool, error) {
		got, _, _, err := r.reader(target, id)(ctx)
		if got == nil {
			return "", false, err
		}
		return stateString(got.State), true, nil
	})
	if ok && !matchesDerivedPlanID(ctx, config, found.target, fileStoreResourceSuffix, found.id) {
		found.warnImportRecovery(diags, scopedImportID(found.target)(found.id), false)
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
				says: createTeardownSays,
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
	if fs.ChangeStopped() {
		if fs.LastChangeFailed() {
			return false, fmt.Errorf("a change to the file store failed, and the store stays active%s",
				stateDetail(fs.StateMessage, stateString(fs.StateReason)))
		}
		if !fs.ConsumersSettled() {
			return false, fmt.Errorf("a change to the file store's consumers failed, and the store stays active%s", unsettledGrants(fs))
		}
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

func fileStoreState(ctx context.Context, fs filestore.FileStore, prior fileStoreModel) (fileStoreModel, diag.Diagnostics) {
	var diags diag.Diagnostics
	md := prior.metadata().read(metadataAnswer{DisplayName: fs.DisplayName, Description: fs.Description})
	consumers := fileStoreConsumersFrom(ctx, fs, prior.Consumers, &diags)
	statuses := fileStoreStatusesFrom(ctx, fs.ConsumerStatus, &diags)
	out := fileStoreSummaryFrom(ctx, fs, &diags)
	out.ID = types.StringValue(fs.Id)
	out.Region = prior.Region
	out.Project = prior.Project
	out.CreateToken = types.StringNull()
	out.Timeouts, out.OnCreateTimeout = prior.Timeouts, prior.OnCreateTimeout
	out.DisplayName = md.DisplayName
	out.Description = md.Description
	out.Etag = stringOrNull(fs.Etag)
	out.Consumers = consumers
	out.ConsumerStatus = statuses
	return out, diags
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

func fileStoreStatusesFrom(ctx context.Context, observed filestore.ConsumerStatuses, diags *diag.Diagnostics) types.Map {
	statuses := make(map[string]fileStoreConsumerStatusModel)
	for ref, status := range observed.ByRef() {
		statuses[ref] = fileStoreConsumerStateFrom(ctx, status, diags)
	}
	out, d := types.MapValueFrom(ctx, fileStoreConsumerStatusType(), statuses)
	diags.Append(d...)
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

func grantableIPv4(ref string) bool {
	addr, err := netip.ParseAddr(ref)
	if err != nil || !addr.Is4() {
		return false
	}
	specialPurpose := addr.IsUnspecified() || addr.IsLoopback() || addr.IsMulticast() || addr.IsLinkLocalUnicast()
	return !specialPurpose && addr != netip.AddrFrom4([4]byte{255, 255, 255, 255})
}

func settledStore(got filestore.FileStore) error {
	// A failed change can keep reconciling true for good, and the detach's own
	// PATCH is what starts the unfinished work again.
	if !got.ChangeStopped() && observedSettlement(fileStoreStates, got).outcome != settled {
		return errors.New("the file store has not settled. Wait before detaching consumers")
	}
	return nil
}

func (r *fileStoreResource) names() nameView {
	return comparing(viewNames(projectScoped(fileStoreResourceSuffix), r.meta, fileStoreStates, func(at plannedID) stateRead[filestore.FileStore] {
		return r.reader(at.target(), at.id)
	}, func(_ plannedID, fs *filestore.FileStore) createLookup {
		l := namedCreateLookup(fs.Id, uidOf(fs.Uid))
		l.state = stateString(fs.State)
		return l
	}), fileStoreStates, comparison[filestore.FileStore]{refusesFileStoreTakeover, fileStoreTakeoverSettings})
}

func refusesFileStoreTakeover(ctx context.Context, p *plannedCreate, _ plannedID, got *filestore.FileStore) (ds diag.Diagnostics) {
	var plan fileStoreModel
	for name, field := range map[string]any{nameShareType: &plan.ShareType, nameCapacityGiB: &plan.CapacityGiB, nameConsumers: &plan.Consumers} {
		if p.plan.GetAttribute(ctx, path.Root(name), field).HasError() {
			p.open = true
			return nil
		}
	}
	refuseDifferentSettings(&ds, fileStoreKind, p.decided(ctx,
		fileStoreFixedSetting(plan, fileStoreModel{ShareType: types.StringValue(got.ShareType)}))...)
	size, asked := path.Root(nameCapacityGiB), plan.CapacityGiB.ValueInt64()
	if p.decides(ctx, size) && observedSettlement(fileStoreStates, *got).outcome == settled && got.CapacityGiB > asked {
		ds.AddAttributeError(size, "A takeover can't shrink the file store", redactDiagnosticText(fmt.Sprintf(
			"The file store %q has %d GiB, and `capacity_gib` is %d. The provider doesn't shrink a settled store. "+
				"Set `capacity_gib` to %d or more.", got.Id, got.CapacityGiB, asked, got.CapacityGiB)))
	}
	if p.decides(ctx, path.Root(nameConsumers)) {
		ds.Append(grantsRefusedBy(got, configuredRefs(plan.Consumers))...)
	}
	return ds
}

func fileStoreTakeoverSettings(_ context.Context, _ plannedID, got *filestore.FileStore, _ bool) (any, error) {
	ungrantable := got.ConsumerStatus.UngrantableGroups(sortedKeys(got.ConsumerStatus.ByRef()))
	return []any{got.ShareType, got.CapacityGiB, observedSettlement(fileStoreStates, *got).outcome, ungrantable}, nil
}

func fileStoreFixedSetting(plan, have fileStoreModel) fixedSetting {
	return fixedSetting{path.Root("share_type"), plan.ShareType.Equal(have.ShareType)}
}
