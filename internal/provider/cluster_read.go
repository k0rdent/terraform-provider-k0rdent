package provider

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func (r *clusterResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	defer recordOptIn(ctx, req.State, &resp.State, &resp.Diagnostics)
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State, &req.State)
	prior := decodeModel[clusterModel](ctx, req.State.Get, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	target, ok := resolveScope(r.meta, prior.Region, prior.Project, &resp.Diagnostics)
	if !ok {
		return
	}

	if emptyRow(ctx, prior, req.Private) {
		resp.State.RemoveResource(ctx)
		return
	}
	h := heldCluster{r.meta.Client, target, prior.ID.ValueString(), cmp.Or(heldUID(ctx, req.Private), prior.UID.ValueString())}
	importing := explicitImport(ctx, req.Private)
	if h.uid == "" && !importing {
		resp.Diagnostics.AddError("Cluster ownership is missing", errMissingHeldUID(scopedImportID(target)(h.id), "id").Error())
		return
	}
	defer r.meta.countRefresh(ctx, h.uid, req, resp)()
	defer r.meta.expectPlan(ctx, projectScoped(clusterResourceSuffix), resp)
	// A row from v0.1.0 that lost its UID has it here from the live cluster, and only as an attribute.
	// An import saves no `cluster_type` before this read, and every create saves one.
	fromOld := !importing && !prior.ClusterType.IsNull() && (prior.UID.IsNull() || heldUID(ctx, req.Private) == "")
	a := h.get(ctx)
	refresh := clusterRefresh{r: r, h: h, prior: prior, req: req, resp: resp, fromOld: fromOld}
	if refresh.acceptAnswer(ctx, a) {
		refresh.record(ctx, a)
	}
}

// record saves what the platform answered for the row's cluster.
func (c clusterRefresh) record(ctx context.Context, a clusterAnswer) {
	r, prior, req, resp := c.r, c.prior, c.req, c.resp
	if !c.bindRefresh(ctx, a) {
		return
	}
	record := c.provenFailure(ctx, loadCreateRecord(ctx, req.Private, c.h.uid), a)
	state, diags := r.model(ctx, clusterObservationAt{a.target, a.cluster}, prior, false, resp.Private)
	if resp.Diagnostics.Append(diags...); resp.Diagnostics.HasError() {
		return
	}
	c.refreshVersionIntent(ctx, &state)
	state.CreateTokenDigest = types.StringValue(tokenDigest(state.createToken))
	state.OwnedCreateTokenDigest = ownershipDigestValue{c.refreshedOwnedToken(state.createToken, record)}
	state.TakeoverShrink = types.StringNull()
	c.refreshDoubt(ctx, &state)
	// An import of an untagged cluster carries no token another state can match.
	if c.uidTakeoverWithoutToken || prior.ClusterType.IsNull() && state.createToken == "" {
		record.Tokenless = tokenlessClusterTag(state.createToken)
	}
	if prior.ClusterType.IsNull() {
		state.ClusterType = importedClusterTypeRef(ctx, r.meta, c.h.target.region, state.ClusterType)
	}
	c.refreshSSHAccess(ctx, &state)
	resp.Diagnostics.Append(recordFailed(ctx, resp.Private, state.State.ValueString(), state.failed)...)
	refreshGroupsExecution(ctx, req, resp, a.snapshot(), a.cluster.SecurityGroups)
	recordClusterRefreshMarker(ctx, req.Private, resp, state.State.ValueString())
	if resp.Private != nil {
		resp.Diagnostics.Append(record.saveRead(ctx, req.Private, resp.Private, a.snapshot(), state.createToken)...)
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
	if !resp.Diagnostics.HasError() {
		resp.Diagnostics.Append(recordUnmanagedPoolCounts(ctx, resp.Private, state, a.cluster)...)
		clearDeferredPoolMetadata(ctx, req, resp)
	}
}

// refreshSSHAccess reads the cluster's SSH users into state. A teardown clears
// them on the platform, so state keeps the users it held.
func (c clusterRefresh) refreshSSHAccess(ctx context.Context, state *clusterModel) {
	prior, resp := c.prior, c.resp
	read, reported, diags := c.r.readSSHAccess(ctx, c.h.target, state.ID.ValueString(), prior.SSHAccess)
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
				shellCommands("terraform apply -replace='<address>'", ", then remove `allow_replace`."), state.ID.ValueString()),
		)
	}
	resp.Diagnostics.Append(recordReleased(ctx, resp.Private, heldSSH)...)
	resp.Diagnostics.Append(holdKeysInState(ctx, resp.Private, state.SSHAccess)...)
	resp.Diagnostics.Append(holdPlatformFingerprints(ctx, c.r.meta, resp.Private, state.SSHAccess, prior.SSHAccess.IsNull())...)
	if reported {
		resp.Diagnostics.Append(recordSSHAccess(ctx, resp.Private)...)
	}
}

func (c clusterRefresh) refreshedOwnedToken(token string, record createRecord) types.String {
	if digest := ownedTokenOf(c.prior, record); digest != "" {
		return types.StringValue(digest)
	}
	previous := c.prior.CreateTokenDigest.ValueString()
	if !c.fromOld && previous == "" {
		return types.StringNull()
	}
	return types.StringValue(legacyOwnedTokenDigest(token, previous))
}

func (c clusterRefresh) acceptAnswer(ctx context.Context, a clusterAnswer) bool {
	h, prior, req, resp := c.h, c.prior, c.req, c.resp
	switch a.kind {
	case clusterAnother:
		reportClusterReplacement(h, a, &resp.Diagnostics)
		resp.Diagnostics.Append(unsettledCreateKey.clear(ctx, resp.Private)...)
		resp.State.RemoveResource(ctx)
		return false
	case clusterGone:
		resp.Diagnostics.Append(unsettledCreateKey.clear(ctx, resp.Private)...)
		resp.State.RemoveResource(ctx)
		return false
	case clusterNoUID:
		keepUnconfirmedCluster(ctx, req, resp, prior, h.uid)
		return false
	case clusterUnreadable:
		addAPIError(&resp.Diagnostics, "read the cluster", a.response, a.raw, a.transport)
		return false
	}
	return true
}

func keepUnconfirmedCluster(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse, prior clusterModel, uid string) {
	// A read without identity cannot refresh the pool labels or taints.
	if unconfirmedClusterCreate(prior, uid) || createUnsettled(ctx, req.Private) {
		resp.Diagnostics.Append(deferredPoolMetadataKey.set(ctx, resp.Private, true)...)
	}
	resp.Diagnostics.AddWarning("The platform didn't confirm which cluster answered",
		"The cluster read omitted its UID. State keeps the previously recorded UID and lifecycle state. This read confirms no readiness. Plan again to retry identity confirmation.")
	resp.Diagnostics.Append(resp.State.Set(ctx, &prior)...)
}

func recordClusterRefreshMarker(ctx context.Context, private privateState, resp *resource.ReadResponse, observed string) {
	if !createUnsettled(ctx, private) {
		return
	}
	switch observed {
	case settledState, failedState:
		resp.Diagnostics.Append(unsettledCreateKey.clear(ctx, resp.Private)...)
	case stateDeleting:
		warnCreateTeardown(&resp.Diagnostics)
	}
}
