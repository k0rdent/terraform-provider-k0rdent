package provider

import (
	"context"
	"encoding/json"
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
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/filestore"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/instancegroup"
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

func (r *fileStoreResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	state, kept := r.ops().Read(ctx, req, resp)
	if kept {
		resp.Diagnostics.Append(recordStoppedChange(ctx, resp.Private, state)...)
	}
}

type fileStoreOps = scopedOps[fileStoreModel, filestore.FileStore]

func (r *fileStoreResource) ops() fileStoreOps {
	return fileStoreOps{
		meta: r.meta, states: fileStoreStates, provisioning: fileStoreProvisioning, addressed: projectScoped(fileStoreResourceSuffix),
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
	return scopedFields{m.Region, m.Project, m.ID.ValueString(), m.UID.ValueString(), m.State, m.Timeouts, m.settlement}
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
	out.undelivered, out.stopped = got.Undelivered(), got.ChangeStopped()
	out.UID = uidValue(got.Uid)
	return out, diags
}

func (r *fileStoreResource) waitForSettled(ctx context.Context, target clusterTarget, id, what string, held *heldAnswer[filestore.FileStore]) error {
	return fileStoreStates.awaitSettled(ctx, r.meta.Wait, what, held.through(r.reader(target, id)))
}

func (r *fileStoreResource) reader(target clusterTarget, id string) stateRead[filestore.FileStore] {
	return checkedRead(target, id, sdkHTTPReader(r.meta.fileStoreScope().Client.FileStoreReader(target.region, target.project, id)))
}

func (r *fileStoreResource) refuseExisting(ctx context.Context, plan tfsdk.Plan, config tfsdk.Config, diags *diag.Diagnostics) (seen seenCreate) {
	target, id, ok := plannedTarget(ctx, r.meta, plan)
	if !ok {
		return seen
	}
	got, _, _, err := r.reader(target, id)(ctx)
	if err != nil || got == nil || goingAway(stateString(got.State)) {
		return seen
	}
	live := namedCreateLookup(got.Id, uidOf(got.Uid))
	live.found, live.state, live.object = true, stateString(got.State), got
	derived := matchesDerivedPlanID(ctx, config, target, fileStoreResourceSuffix, id)
	key, known := plannedKey(ctx, config, id, derived, false, diags)
	seen = seenCreate{key: key, undecided: !known, live: live, importID: scopedImportID(target)(id)}
	if known {
		foundObject{kind: fileStoreKind, key: key, live: live, importID: seen.importID,
			takes: "Apply adopts the file store and updates its size, consumers, display name and description."}.warn(diags)
	} else if !diags.HasError() {
		foundObject{kind: fileStoreKind, key: key, live: live}.warnUndecided(diags)
	}
	return seen
}

func (r *fileStoreResource) names() nameView {
	v := viewNames(projectScoped(fileStoreResourceSuffix), r.meta, fileStoreStates, func(at plannedID) stateRead[filestore.FileStore] {
		return r.reader(at.target(), at.id)
	}, func(_ plannedID, fs *filestore.FileStore) createLookup {
		l := namedCreateLookup(fs.Id, uidOf(fs.Uid))
		l.state = stateString(fs.State)
		return l
	})
	v.needs, v.unmet, v.unmetAtApply = r.replacementNeeds, r.unmetReplacement, r.unmetReplacementAtApply
	v.references = []string{nameShareType, nameConsumers}
	v.planTakeover = planTakeoverOf(planFileStoreTakeover)
	return comparing(v, fileStoreStates, comparison[filestore.FileStore]{refusesFileStoreTakeover, fileStoreTakeoverSettings})
}

// planFileStoreTakeover shows what a takeover takes away from the store.
func planFileStoreTakeover(ctx context.Context, p *plannedCreate, got *filestore.FileStore, resp *resource.ModifyPlanResponse) {
	var capacity types.Int64
	if !p.plan.GetAttribute(ctx, path.Root(nameCapacityGiB), &capacity).HasError() {
		if decrease := planFileStoreDecrease(ctx, types.Int64Value(got.CapacityGiB), capacity, got.Id, uidOf(got.Uid), resp); decrease != "" {
			resp.Diagnostics.Append(fileStoreDecreaseKey.set(ctx, resp.Private, decrease)...)
		}
	}
	warnFileStoreConsumerRemovals(ctx, p, got, &resp.Diagnostics)
}

func warnFileStoreConsumerRemovals(ctx context.Context, p *plannedCreate, got *filestore.FileStore, diags *diag.Diagnostics) {
	at := path.Root(nameConsumers)
	if !explicitTakeoverValue(ctx, p, at) {
		return
	}
	var ds diag.Diagnostics
	want := decodeModel[fileStoreModel](ctx, p.plan.Get, &ds)
	have, more := projectFileStore(ctx, *got, want)
	if !ds.HasError() && !more.HasError() {
		want, _ = want.keepingConsumers(ctx, have)
		warnTakeoverRemoval(diags, at, nameConsumers, fileStoreKind, got.Id,
			removedTakeoverEntries(configuredRefs(have.Consumers), configuredRefs(want.Consumers)))
	}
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
	if p.decides(ctx, path.Root(nameConsumers)) {
		ds.Append(grantsRefusedBy(got, configuredRefs(plan.Consumers))...)
		have := fileStoreConsumersFrom(ctx, *got, plan.Consumers, &ds)
		ds.Append(fileStoreConsumerOmissions(ctx, plan.Consumers, have)...)
	}
	return ds
}

func fileStoreTakeoverSettings(_ context.Context, _ plannedID, got *filestore.FileStore, _ bool) (any, error) {
	ungrantable := got.ConsumerStatus.UngrantableGroups(sortedKeys(got.ConsumerStatus.ByRef()))
	return []any{got.ShareType, got.CapacityGiB, ungrantable, got.Consumers}, nil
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
	out.Timeouts, out.OnCreateTimeout, out.AdoptUID = prior.Timeouts, prior.OnCreateTimeout, prior.AdoptUID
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
	// After a failed change, reconciling can stay true indefinitely. The
	// detach PATCH restarts the unfinished work.
	if !got.ChangeStopped() && observedSettlement(fileStoreStates, got).outcome != settled {
		return errors.New("the file store has not settled. Wait before detaching consumers")
	}
	return nil
}

func fileStoreFixedSetting(plan, have fileStoreModel) fixedSetting {
	return fixedSetting{path.Root("share_type"), plan.ShareType.Equal(have.ShareType)}
}

func (r *fileStoreResource) replacementNeeds(ctx context.Context, plan tfsdk.Plan, config tfsdk.Config, next plannedID) string {
	var consumers types.Map
	ids := map[string]struct{}{}
	if !config.GetAttribute(ctx, path.Root(nameConsumers), &consumers).HasError() {
		for id, elem := range consumers.Elements() {
			if entry, ok := elem.(types.Object); ok {
				if kind, ok := entry.Attributes()["type"].(types.String); ok && kind.ValueString() == string(k0rdent.ConsumerTypeInstanceGroup) {
					ids[id] = struct{}{}
				}
			}
		}
	}
	return replacementReferences{plannedString(ctx, plan, nameShareType), r.meta.referenceGroups(next, instanceGroupResourceSuffix, ids)}.encode()
}

func (r *fileStoreResource) unmetReplacement(ctx context.Context, next plannedID, needs string) (createRefusal, error) {
	refs, why, err := r.unmetShareType(ctx, next, needs)
	if err != nil || !why.none() {
		return why, err
	}
	return unmetGroups(ctx, next, instanceGroupKind, refs.Groups, r.lookUpGroup(next))
}

func (r *fileStoreResource) unmetReplacementAtApply(ctx context.Context, next plannedID, needs string) (createRefusal, error) {
	refs, why, err := r.unmetShareType(ctx, next, needs)
	if err != nil || !why.none() {
		return why, err
	}
	return r.meta.awaitGroups(ctx, next, instanceGroupResourceSuffix, instanceGroupKind, refs.Groups, r.lookUpGroup(next))
}

func (r *fileStoreResource) unmetShareType(ctx context.Context, next plannedID, needs string) (refs replacementReferences, why createRefusal, err error) {
	if err = json.Unmarshal([]byte(needs), &refs); err != nil || refs.Type == "" {
		return refs, createRefusal{}, err
	}
	_, err = r.meta.shareTypeScope().Client.GetShareType(ctx, next.region, refs.Type)
	if errors.Is(err, k0rdent.ErrNotFound) {
		return refs, missingCatalogReference("share type", refs.Type, next.region), nil
	}
	return refs, createRefusal{}, err
}

func (r *fileStoreResource) lookUpGroup(next plannedID) lookUpReference {
	group := instanceGroupResource{resourceConfig: r.resourceConfig}
	return func(ctx context.Context, id string) createLookup {
		return lookupCreate(ctx, group.reader(next.target(), id), func(g *instancegroup.Group) createLookup {
			return createLookup{state: stateString(g.State)}
		})
	}
}
