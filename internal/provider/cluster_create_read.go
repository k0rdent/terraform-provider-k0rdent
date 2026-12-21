package provider

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

func (r *clusterResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	defer recordOptIn(ctx, req.Plan, &resp.State, &resp.Diagnostics)
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State)
	var plan clusterModel
	ctx, cancel, target, ok := beginScoped(ctx, req.Plan.Get, timeouts.Value.Create, &resp.Diagnostics, r.meta, clusterStates, &plan)
	if !ok {
		return
	}
	defer cancel()

	key := clusterCreateKey(ctx, req.Config, plan, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	body := clusterCreateBody(ctx, req.Config, plan, key, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}

	var observed clusterCreateObservation
	if key.durableToken {
		observed.token = key.token
		observed.durableToken = key.durableToken
	}
	timeoutID := timeoutMetadataID("clusterId")
	create := convergingCreate{
		key:          key,
		kind:         nameCluster,
		what:         "create the cluster",
		resourceName: ResourceName(clusterResourceSuffix),
		importID:     scopedImportID(target),
		send: func(ctx context.Context) createAnswer {
			result, err := r.meta.clusterScope().Client.CreateCluster(ctx, target.region, target.project, body)
			return observed.recordCreateAnswer(key.id, result, err, timeoutID)
		},
		lookup:       clusterCreateLookup(heldCluster{client: r.meta.Client, target: target}, &observed),
		timeoutID:    timeoutID,
		retryOn:      []string{conflictVersion},
		retryWait:    r.meta.Wait,
		tokenSetting: true,
		claims:       r.meta.claims,
	}
	r.finishClusterCreate(ctx, create, target, req.Plan, plan, &observed, resp)
	keepDestroySettings(ctx, plan, &resp.State, &resp.Diagnostics)
	// An adopt-only plan was compared at plan time. A plain create can only tell at apply that it adopted.
	if !plan.AdoptOnly.ValueBool() && !observed.createdHere && key.durableToken {
		refuseAdoptedDrift(create, req.Plan, &resp.State, &resp.Diagnostics)
	}
	if !resp.State.Raw.IsNull() {
		resp.Diagnostics.Append(recordSSHAccess(ctx, resp.Private)...)
		if observed.createdHere {
			resp.Diagnostics.Append(saveFingerprints(ctx, resp.Private, fingerprintsOf(sentKeys(body.SshAccess)))...)
		}
	}
}

func (r *clusterResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	defer recordOptIn(ctx, req.State, &resp.State, &resp.Diagnostics)
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State, &req.State)
	var prior clusterModel
	resp.Diagnostics.Append(req.State.Get(ctx, &prior)...)
	if resp.Diagnostics.HasError() {
		return
	}
	target, ok := resolveScope(r.meta, prior.Region, prior.Project, &resp.Diagnostics)
	if !ok {
		return
	}

	h := heldCluster{r.meta.Client, target, prior.ID.ValueString(), heldUID(ctx, req.Private)}
	record := loadCreateRecord(ctx, req.Private, h.uid)
	a := h.get(ctx)
	switch a.kind {
	case clusterGone:
		resp.State.RemoveResource(ctx)
		return
	case clusterAnother:
		importAdvice := !record.recoversUnattended(prior.OnCreateTimeout) ||
			record.TokenSent && !record.matchesToken(createTokenOf(presentMap(a.cluster.Tags)))
		addAnotherObject(&resp.Diagnostics, nameCluster, h.id, h.uid, a.uid,
			importAdvice && !prior.AdoptOnly.ValueBool())
		droppedFor.Store(h.id, a.uid)
		resp.State.RemoveResource(ctx)
		return
	case clusterNoUID:
		resp.Diagnostics.AddWarning("The platform didn't confirm which cluster answered",
			"The cluster read omitted its UID. State keeps the previously recorded UID and lifecycle state. This read confirms no readiness. Plan again to retry identity confirmation.")
		resp.Diagnostics.Append(resp.State.Set(ctx, &prior)...)
		return
	case clusterUnreadable:
		addAPIError(&resp.Diagnostics, "read the cluster", a.response, a.raw, a.transport)
		return
	}
	state, diags := r.model(ctx, target, *a.cluster, prior, false)
	if resp.Diagnostics.Append(diags...); resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(recordUID(ctx, resp.Private, a.uid)...)
	if prior.ClusterType.IsNull() {
		state.ClusterType = importedClusterTypeRef(ctx, r.meta, target.region, state.ClusterType)
	}
	read, reported, diags := r.readSSHAccess(ctx, target, state.ID.ValueString(), prior.SSHAccess)
	resp.Diagnostics.Append(diags...)
	released := slices.Contains(clusterStates.released, state.State.ValueString())
	var heldSSH bool
	state.SSHAccess, heldSSH = heldThroughTeardown(released, noSSHUsers(read), read, clusterSSHAccessState(prior.SSHAccess))
	if heldSSH && state.State.ValueString() == string(k0rdent.ClusterStateFailed) {
		resp.Diagnostics.AddWarning(
			"The platform reports no SSH users on this failed cluster",
			fmt.Sprintf("%q is `failed` and the platform answers no SSH users for it, which is what a "+
				"delete whose teardown failed leaves. State keeps the configured `ssh_access` so a "+
				"destroy can run again. If the cluster is meant to stay, only the platform's record "+
				"of those users is gone: SSH access is set when a node is provisioned and isn't "+
				"removed from a running one, so its nodes may still take their keys. To revoke them, "+
				"destroy the cluster, or set `allow_replace = true`, replace it with "+
				"`terraform apply -replace`, then remove `allow_replace`.", state.ID.ValueString()),
		)
	}
	resp.Diagnostics.Append(recordReleased(ctx, resp.Private, heldSSH)...)
	resp.Diagnostics.Append(holdKeysInState(ctx, resp.Private, state.SSHAccess)...)
	resp.Diagnostics.Append(holdPlatformFingerprints(ctx, r.meta, resp.Private, state.SSHAccess, prior.SSHAccess.IsNull())...)
	if reported {
		resp.Diagnostics.Append(recordSSHAccess(ctx, resp.Private)...)
	}
	resp.Diagnostics.Append(recordFailed(ctx, resp.Private, state.State.ValueString(), state.failed)...)
	if resp.Private != nil && a.uid != "" {
		resp.Diagnostics.Append(record.saveRead(ctx, req.Private, resp.Private, a.snapshot(), state.createToken)...)
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (u *clusterUpdate) admitChange(ctx context.Context) bool {
	resp := u.resp
	refusalCtx, refusalCancel := withTimeout(ctx, u.plan.Timeouts.Update, u.r.meta.Wait.Timeout, &resp.Diagnostics)
	defer refusalCancel()
	if resp.Diagnostics.HasError() {
		return false
	}

	if from, to, lowered := storageLowered(u.plan, u.state); lowered {
		addLoweredCeilingError(&resp.Diagnostics, from, to)
		return false
	}
	return !u.refuseEmptyPoolScale(refusalCtx, &resp.Diagnostics) &&
		!u.r.refuseVersionChange(refusalCtx, u.h.target, u.h.id, u.plan, u.state, u.req.Private, &resp.Diagnostics)
}

func (u *clusterUpdate) refuseEmptyPoolScale(ctx context.Context, diags *diag.Diagnostics) bool {
	if !u.r.guardsEmptyPoolScale() {
		return false
	}
	want, have, poolDiags := u.r.poolCounts(ctx, u.h, u.plan, u.observed)
	diags.Append(poolDiags...)
	for _, pool := range emptyPoolsGrowing(want, have) {
		diags.AddAttributeError(path.Root(nameNodePool).AtMapKey(pool), emptyPoolScaleSummary,
			emptyPoolScaleAdvice(pool)+" Apply refused before changing the cluster.")
	}
	return diags.HasError()
}

func (u *clusterUpdate) write(ctx, outer context.Context, resumed resumable[clusterModel]) bool {
	md, metadataChanged, diags := u.plan.metadata().patch(ctx, u.state.metadata())
	u.resp.Diagnostics.Append(diags...)
	if u.resp.Diagnostics.HasError() {
		return false
	}
	u.metadataChanged = metadataChanged || u.retag

	if !u.writeMetadata(ctx, md) || !u.writeSecurityGroups(ctx) || !u.writeStorage(ctx) || !u.upgradeOrScale(ctx) {
		return false
	}

	if !u.queued && !u.metadataChanged {
		u.sendNothing(ctx, outer, resumed)
		return false
	}
	return u.awaitWrites(ctx)
}

func (u *clusterUpdate) sendNothing(ctx, outer context.Context, resumed resumable[clusterModel]) {
	if u.plan.OnDestroyBusy.Equal(u.state.OnDestroyBusy) && resumed.finish(outer, *u.req, u.resp) {
		return
	}
	next := planOverPrior(u.plan, u.state)
	u.resp.Diagnostics.Append(u.resp.State.Set(ctx, &next)...)
}

func (u *clusterUpdate) writeMetadata(ctx context.Context, md metadataFields) bool {
	if !u.metadataChanged {
		return true
	}
	resp := u.resp
	switch {
	case u.retag:
		tags := md.Tags
		if tags == nil {
			var diags diag.Diagnostics
			tags, diags = optionalStringMap(ctx, u.state.metadata().sent())
			if resp.Diagnostics.Append(diags...); resp.Diagnostics.HasError() {
				return false
			}
			if tags == nil {
				tags = &map[string]string{}
			}
		}
		md.Tags = keepCreateToken(tags, u.token)
	case md.Tags != nil:
		md.Tags = keepCreateToken(md.Tags, u.remoteToken)
	}
	updated, sent := u.patch(ctx, "update the cluster", "metadata update", k0rdent.ClusterUpdateRequest{
		DisplayName: md.DisplayName,
		Description: md.Description,
		Tags:        md.Tags,
	})
	u.leftFailed = u.state.State.ValueString() == string(k0rdent.ClusterStateFailed) &&
		updated != nil && updated.State != nil &&
		*updated.State == k0rdent.ClusterStateFailed
	return sent
}

func (u *clusterUpdate) writeSecurityGroups(ctx context.Context) bool {
	// A PATCH of its own: the platform answers 422 to `securityGroups` sent with any other field.
	if !securityGroupsChanged(u.plan, u.state) {
		return true
	}
	if !u.confirm(ctx) {
		return false
	}
	u.queued = true
	groups, diags := optionalStringList(ctx, u.plan.SecurityGroups)
	if u.resp.Diagnostics.Append(diags...); u.resp.Diagnostics.HasError() {
		return false
	}
	if _, sent := u.patch(ctx, "change the cluster's security groups", "security group update",
		k0rdent.ClusterUpdateRequest{SecurityGroups: groups}); !sent {
		return false
	}
	if err := u.r.waitForCluster(ctx, u.h, "the cluster to apply its security groups", u.h.reader("security group poll")); err != nil {
		addClusterWaitError(&u.resp.Diagnostics, "The cluster did not settle after its security groups changed",
			changeKeepsRunning, err)
	}
	return !u.resp.Diagnostics.HasError()
}

// patch sends one cluster PATCH. The answer is a decoded 200 cluster or a decoded 202 queued workflow.
func (u *clusterUpdate) patch(ctx context.Context, what apiCall, sent string, body k0rdent.ClusterUpdateRequest) (*cluster.Observation, bool) {
	updated, httpResp, respBody, err := sdkResult(u.r.meta.clusterScope().Client.UpdateCluster(ctx, u.h.target.region, u.h.target.project, u.h.id, body))
	if updated == nil {
		addAPIError(&u.resp.Diagnostics, what, httpResp, respBody, err)
		return nil, false
	}
	noteSent(ctx, sent)
	if statusOf(httpResp) == http.StatusAccepted {
		return nil, true
	}
	return updated, true
}

func (u *clusterUpdate) writeStorage(ctx context.Context) bool {
	if !storageRaised(u.plan, u.state) {
		return true
	}
	if !u.confirm(ctx) {
		return false
	}
	u.queued = true
	wait := func(ctx context.Context) error {
		return u.r.waitForCluster(ctx, u.h, "the cluster to settle before raising its storage ceiling", u.h.reader("storage poll"))
	}
	u.resp.Diagnostics.Append(u.r.raiseStorage(ctx, u.h, u.plan.StorageCeilingGiB, wait)...)
	return !u.resp.Diagnostics.HasError()
}

func (u *clusterUpdate) upgradeOrScale(ctx context.Context) bool {
	resp := u.resp
	if (u.metadataChanged || u.queued) && !u.confirm(ctx) {
		return false
	}
	switch change, _ := classifyRefChange(u.plan.ClusterType.ValueString(), boundRef(u.state),
		k0rdent.ClusterState(u.state.State.ValueString())); change {
	case refUpgrade, refRefused:
		u.queued = true
		resp.Diagnostics.Append(u.r.upgrade(ctx, u.h, u.plan, &resp.State)...)
	default:
		want, have, d := u.r.poolCounts(ctx, u.h, u.plan, u.state)
		resp.Diagnostics.Append(d...)
		if !resp.Diagnostics.HasError() {
			up, down := poolChanges(want, have)
			u.queued = u.queued || len(up.NodePools)+len(down.NodePools) > 0
			resp.Diagnostics.Append(u.r.scaleEach(ctx, u.h, up, down)...)
		}
	}
	return !resp.Diagnostics.HasError()
}

func (u *clusterUpdate) awaitWrites(ctx context.Context) bool {
	if u.queued || !u.leftFailed {
		if err := u.r.waitForCluster(ctx, u.h, "the cluster to finish updating", u.h.reader("update poll")); err != nil {
			addClusterWaitError(&u.resp.Diagnostics, "The cluster did not settle after the change", changeKeepsRunning, err)
			return false
		}
	}
	return true
}

func (u *clusterUpdate) readback(ctx context.Context) {
	r, resp := u.r, u.resp
	prior := recordedOver(ctx, u.plan, &resp.State)
	next, found, diags, err := settledRead(ctx, u.plan.State, clusterStates.settle,
		func(ctx context.Context) (clusterModel, bool, diag.Diagnostics) {
			return r.projectAnswer(ctx, u.h.target, u.h.get(ctx), prior, "final readback", "read the cluster", false)
		},
		func(m clusterModel) types.String { return m.State },
		func(ctx context.Context) error {
			return r.waitForCluster(ctx, u.h, "the cluster to finish updating", u.h.reader("update poll"))
		})
	resp.Diagnostics.Append(diags...)
	if err != nil {
		addClusterWaitError(&resp.Diagnostics, "The cluster did not settle after the change", changeKeepsRunning, err)
	}
	if resp.Diagnostics.HasError() {
		return
	}
	if !found {
		resp.Diagnostics.AddError(
			"The cluster disappeared during the update",
			fmt.Sprintf("Reading %q after the change answered 404.", u.h.id),
		)
		return
	}
	u.record.observeTag(next.uid, next.createToken)
	resp.Diagnostics.Append(resp.State.Set(ctx, &next)...)
}

func (r *clusterResource) poolCounts(ctx context.Context, h heldCluster, plan, state clusterModel) (want, have map[string]int, diags diag.Diagnostics) {
	want, d := clusterPoolsFromModel(ctx, plan.NodePool)
	diags.Append(d...)
	have, d = clusterPoolsFromModel(ctx, state.NodePool)
	diags.Append(d...)
	if diags.HasError() {
		return nil, nil, diags
	}
	for pool := range want {
		if _, known := have[pool]; known {
			continue
		}
		settled, ok := r.settledCounts(ctx, h, &diags)
		if !ok {
			return nil, nil, diags
		}
		for p, n := range settled {
			if _, known := have[p]; !known {
				have[p] = n
			}
		}
		break
	}
	return want, have, diags
}

func (r *clusterResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State)
	var state clusterModel
	ctx, cancel, target, ok := beginScoped(ctx, req.State.Get, timeouts.Value.Delete, &resp.Diagnostics, r.meta, clusterStates, &state)
	if !ok {
		return
	}
	defer cancel()
	h := heldCluster{r.meta.Client, target, state.ID.ValueString(), heldUID(ctx, req.Private)}
	if claimedByReplacement(r.meta.claims, &resp.Diagnostics, nameCluster, h.id, func() (string, bool) { return cmp.Or(h.uid, state.UID.ValueString()), true }) {
		return
	}
	record := loadCreateRecord(ctx, req.Private, h.uid)
	r.destroy(ctx, h, destroyBusyOf(state.OnDestroyBusy), record.recoversUnattended(state.OnCreateTimeout), record, &resp.Diagnostics)
}

func (r *clusterResource) destroy(ctx context.Context, h heldCluster, onBusy string, keep bool, record createRecord, diags *diag.Diagnostics) {
	path, err := deleteRequestPath(k0rdent.NewDeleteClusterRequest(deleteRequestOrigin(r.meta.Endpoint), h.target.region, h.target.project, h.id))
	if err != nil {
		addAPIError(diags, opDeleteCluster, nil, nil, err)
		return
	}
	ctx = watchDeleteAnswers(ctx, path)
	if !r.startDelete(ctx, h, onBusy, keep, record, diags) {
		return
	}
	err = r.waitForDeleted(ctx, h)
	var another anotherObject
	switch {
	case errors.Is(err, errHeldClusterGone):
	case err == nil, errors.As(err, &another):
		clusterStates.reportDeleteWait(diags, err)
	default:
		reportDeleteOutcome(ctx, diags, nameCluster, err, func() { clusterStates.reportDeleteWait(diags, err) })
	}
}

func securityGroupsChanged(plan, state clusterModel) bool {
	if plan.SecurityGroups.IsNull() || plan.SecurityGroups.IsUnknown() {
		return false
	}
	return !plan.SecurityGroups.Equal(state.SecurityGroups)
}

func (r *clusterResource) reportExistingCreate(ctx context.Context, plan tfsdk.Plan, diags *diag.Diagnostics,
	found existing, a clusterAnswer, configuredToken types.String, adoptOnly types.Bool) {
	id, token := found.id, createTokenOf(presentMap(a.cluster.Tags))
	found.busyNote = " With `on_destroy_busy = \"wait\"`, it waits for the operation to finish instead of " +
		"cancelling it."
	if configuredToken.IsUnknown() {
		diags.AddAttributeWarning(path.Root("id"), fmt.Sprintf("The create token for cluster %q isn't known at plan time", id),
			"If this plan lists a create for it, applying requires the original token before it can adopt. If it lists a replace, applying deletes the cluster first.")
		return
	}
	if matchesCreateToken(configuredToken.ValueString(), token) {
		found.warnTokenMatch(diags, adoptOnly.ValueBool())
		if !adoptOnly.ValueBool() {
			r.warnPlainCreateDrift(ctx, adoptedCreate{target: found.target, id: id, cluster: *a.cluster}, plan, diags)
		}
		return
	}
	if adoptOnly.ValueBool() {
		found.refuseAdopt(diags, token, false)
		return
	}
	if token == "" && a.uid != "" && wasDropped(id, a.uid) {
		found.warnDropped(diags, configuredToken.IsNull())
		return
	}
	if !configuredToken.IsNull() {
		found.reportConfiguredTokenMismatch(diags, token)
		return
	}
	if token != "" {
		found.warnReplacing(diags)
		return
	}
	found.refuse(diags)
}

func (e existing) reportConfiguredTokenMismatch(diags *diag.Diagnostics, token string) {
	if token == "" {
		e.refuseTokenMismatch(diags)
	} else {
		diags.AddAttributeWarning(path.Root("id"), fmt.Sprintf("Cluster %q has a different create token", e.id),
			"If this plan lists a create for it, applying refuses to adopt it. If it lists a replace, applying deletes the cluster first. Only apply a replacement if that's what you intend.")
	}
}
