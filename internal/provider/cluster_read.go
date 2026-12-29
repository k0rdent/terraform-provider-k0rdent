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

func (c clusterRefresh) keepReadReceipt(ctx context.Context, state *clusterModel) {
	from, to, uid, prior, ds := c.req.Private, c.resp.Private, c.h.uid, c.prior, &c.resp.Diagnostics
	receipt, hasReceipt := ownershipReceiptKey.get(ctx, from)
	if uid == "" && !hasReceipt && prior.CreateReceiptDigest.ValueString() == "" {
		receipt = state.ownershipReceipt
		recordOwnershipReceipt(ctx, to, receipt, ds)
	}
	if receipt != "" && prior.CreateReceiptDigest.ValueString() == "" {
		state.CreateReceiptDigest = types.StringValue(receiptDigest(receipt))
	}
}

var clusterReplacedKey = privateKey[bool]{"cluster_replaced", "the cluster UID mismatch"}

func (r *clusterResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	defer recordOptIn(ctx, req.State, &resp.State, &resp.Diagnostics)
	defer recordTokenDigest(ctx, resp.Private, &resp.State, &resp.Diagnostics)
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State, &req.State)
	prior := decodeModel[clusterModel](ctx, req.State.Get, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	target, ok := resolveScope(r.meta, prior.Region, prior.Project, &resp.Diagnostics)
	if !ok {
		return
	}

	h := heldCluster{r.meta.Client, target, prior.ID.ValueString(), cmp.Or(heldUID(ctx, req.Private), prior.UID.ValueString())}
	importing := explicitImport(ctx, req.Private)
	if h.uid == "" && !importing {
		resp.Diagnostics.AddError("Cluster ownership is missing", errMissingProof.Error())
		return
	}
	record := loadCreateRecord(ctx, req.Private, h.uid)
	a := h.get(ctx)
	refresh := clusterRefresh{r: r, h: h, prior: prior, req: req, resp: resp}
	if !refresh.acceptAnswer(ctx, a, record) {
		return
	}
	recorded, owned := refresh.refreshClusterPin(ctx, a, importing)
	if !recorded {
		return
	}
	state, diags := r.model(ctx, clusterObservationAt{a.target, a.cluster}, prior, false, resp.Private)
	if resp.Diagnostics.Append(diags...); resp.Diagnostics.HasError() {
		return
	}
	refresh.refreshVersionIntent(ctx, &state)
	refresh.keepReadReceipt(ctx, &state)
	if importing {
		// A list read has no private data to copy the digest from.
		state.CreateTokenDigest = types.StringValue(tokenDigest(state.createToken))
	}
	resp.Diagnostics.Append(recordUID(ctx, resp.Private, a.uid)...)
	if prior.ClusterType.IsNull() {
		state.ClusterType = importedClusterTypeRef(ctx, r.meta, target.region, state.ClusterType)
	}
	refresh.refreshSSHAccess(ctx, &state)
	resp.Diagnostics.Append(recordFailed(ctx, resp.Private, state.State.ValueString(), state.failed)...)
	if owned {
		refreshGroupsExecution(ctx, req, resp, a.snapshot())
		recordClusterRefreshMarker(ctx, req.Private, resp, state.State.ValueString())
	}
	if owned && resp.Private != nil && a.uid != "" {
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
				"`terraform apply -replace=<address>`, then remove `allow_replace`.", state.ID.ValueString()),
		)
	}
	resp.Diagnostics.Append(recordReleased(ctx, resp.Private, heldSSH)...)
	resp.Diagnostics.Append(holdKeysInState(ctx, resp.Private, state.SSHAccess)...)
	resp.Diagnostics.Append(holdPlatformFingerprints(ctx, c.r.meta, resp.Private, state.SSHAccess, prior.SSHAccess.IsNull())...)
	if reported {
		resp.Diagnostics.Append(recordSSHAccess(ctx, resp.Private)...)
	}
}

func (c clusterRefresh) acceptAnswer(ctx context.Context, a clusterAnswer, record createRecord) bool {
	h, prior, req, resp := c.h, c.prior, c.req, c.resp
	switch a.kind {
	case clusterAnother:
		reportClusterReplacement(h, prior, record, a, &resp.Diagnostics)
		droppedFor.Store(h.id, a.uid)
		// Core discards refresh warnings during destroy. Keep the original
		// identity so Delete can verify it again and report the mismatch.
		resp.Diagnostics.Append(clusterReplacedKey.set(ctx, resp.Private, true)...)
		resp.State = req.State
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
	resp.Diagnostics.Append(clusterReplacedKey.clear(ctx, resp.Private)...)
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
