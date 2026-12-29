package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework/diag"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

func (u *clusterUpdate) metadataPatch(ctx context.Context) (metadataFields, bool, diag.Diagnostics) {
	plan := u.plan.metadata()
	if !u.hasSavedPlanBase() {
		return plan.patch(ctx, u.state.metadata())
	}
	prior := u.prior.metadata()
	md, changed, diags := plan.patch(ctx, prior)
	// The refreshed cluster supplies evidence for the write permit. The
	// saved plan and its prior state determine which fields to send.
	if plan.DisplayName.Equal(prior.DisplayName) {
		md.DisplayName = nil
	}
	if plan.Description.Equal(prior.Description) {
		md.Description = nil
	}
	if sameTags(plan.sent(), prior.sent()) {
		md.Tags = nil
	}
	return md, changed, diags
}

func (u *clusterUpdate) writeMetadata(ctx context.Context, md metadataFields) bool {
	if !u.metadataChanged {
		return true
	}
	tags, ok := u.metadataTags(ctx, md.Tags)
	if !ok {
		return false
	}
	md.Tags = tags
	confirmedUnclaimed := !u.unconfirmed && u.claim == nil
	u.metadataOnly = confirmedUnclaimed && !u.retag && u.claimReceipt == "" && onlyProviderSettingsChanged(u.plan, u.prior)
	ctx = context.WithValue(ctx, clusterMetadataPatchKey{}, md)
	if u.retag {
		u.resp.Diagnostics.Append(nextTokenKey.set(ctx, u.resp.Private, receiptDigest(u.token))...)
	}
	updated, sent := u.patch(ctx, "update the cluster", "metadata update", k0rdent.ClusterUpdateRequest{
		DisplayName: md.DisplayName,
		Description: md.Description,
		Tags:        md.Tags,
	})
	if sent {
		u.pinSentTags(watchedPin(ctx))
	}
	u.metadataOnly = u.metadataOnly && updated != nil
	u.leftFailed = u.state.State.ValueString() == string(k0rdent.ClusterStateFailed) &&
		updated != nil && updated.State != nil &&
		*updated.State == k0rdent.ClusterStateFailed
	return sent
}

// pinSentTags makes later checks expect the ownership tags this update sent.
func (u *clusterUpdate) pinSentTags(p *objectPin) {
	if p == nil {
		return
	}
	if u.claim != nil {
		p.proof.Receipt = receiptDigest(u.claimReceipt)
	}
	if u.retag {
		p.proof.Token = receiptDigest(u.token)
	}
}

func (u *clusterUpdate) metadataTags(ctx context.Context, tags *map[string]string) (*map[string]string, bool) {
	token := u.remoteToken
	if u.retag {
		token = u.token
	}
	switch {
	case u.retag || u.claimReceipt != "":
		var ok bool
		if tags, ok = u.tagsToRetag(ctx, tags); !ok {
			return nil, false
		}
		tags = keepCreateToken(tags, token)
	case tags != nil:
		tags = keepCreateToken(tags, u.remoteToken)
	}
	receipt := u.state.ownershipReceipt
	if u.claimReceipt != "" {
		receipt = u.claimReceipt
	}
	if tags != nil && receipt != "" {
		tags = withOwnershipReceipt(tags, receipt)
	}
	return tags, true
}

func (u *clusterUpdate) tagsToRetag(ctx context.Context, tags *map[string]string) (*map[string]string, bool) {
	if tags != nil {
		return tags, true
	}
	sent, diags := optionalStringMap(ctx, u.state.metadata().sent())
	if u.resp.Diagnostics.Append(diags...); u.resp.Diagnostics.HasError() {
		return nil, false
	}
	if sent == nil {
		sent = &map[string]string{}
	}
	return sent, true
}

// changesSecurityGroups compares the plan with the state it was made from as
// well as the live list, so a list that moved after the plan isn't sent back.
func (u *clusterUpdate) changesSecurityGroups() bool {
	if u.resendGroups {
		return true
	}
	if u.hasSavedPlanBase() && u.plan.SecurityGroups.Equal(u.prior.SecurityGroups) {
		return false
	}
	return securityGroupsChanged(u.plan, u.state)
}

func (u *clusterUpdate) writeSecurityGroups(ctx context.Context) bool {
	// A PATCH of its own: the platform answers 422 to `securityGroups` sent with any other field.
	if !u.changesSecurityGroups() {
		return true
	}
	if !u.confirm(ctx) {
		return false
	}
	u.queued = true
	groups, diags := optionalStringList(ctx, u.groupsToSend())
	if u.resp.Diagnostics.Append(diags...); u.resp.Diagnostics.HasError() {
		return false
	}
	before, heldBefore := u.confirmation, u.observed.SecurityGroups
	patchCtx := context.WithValue(ctx, clusterGroupsPatchKey{}, true)
	if _, sent := u.patch(patchCtx, "change the cluster's security groups", "security group update",
		k0rdent.ClusterUpdateRequest{SecurityGroups: groups}); !sent {
		u.recordUnansweredGroups(ctx, before, heldBefore)
		return false
	}
	if err := u.r.waitForCluster(ctx, u.h, "the cluster to apply its security groups", u.afterWrites(u.updateReader("security group poll"))); err != nil {
		addClusterWaitError(&u.resp.Diagnostics, "The cluster did not settle after its security groups changed",
			changeKeepsRunning, err)
		return false
	}
	u.resendGroups = false
	u.resp.Diagnostics.Append(clusterGroupsExecutionKey.clear(ctx, u.resp.Private)...)
	return !u.resp.Diagnostics.HasError()
}

// patch sends one cluster PATCH. The answer is a decoded 200 cluster or a decoded 202 queued workflow.
func (u *clusterUpdate) patch(ctx context.Context, what apiCall, sent string, body k0rdent.ClusterUpdateRequest) (*cluster.Observation, bool) {
	updated, httpResp, respBody, err := sdkResult(managedWrite(ctx, func(ctx context.Context) (behavior.Result[cluster.Observation], error) {
		return u.r.meta.clusterScope().Client.UpdateCluster(ctx, u.h.target.region, u.h.target.project, u.h.id, body)
	}))
	if updated == nil {
		addAPIError(&u.resp.Diagnostics, what, httpResp, respBody, err)
		return nil, false
	}
	noteSent(ctx, sent)
	if execution := snapshotOfCluster(*updated).execution; ctx.Value(clusterGroupsPatchKey{}) == true && execution != "" {
		// Recorded before the wait, so a stopped apply still leaves it.
		u.groupsExecution = execution
		u.resp.Diagnostics.Append(clusterGroupsExecutionKey.set(ctx, u.resp.Private, execution)...)
	}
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
		return u.r.waitForCluster(ctx, u.h, "the cluster to settle before raising its storage ceiling", u.updateReader("storage poll"))
	}
	u.resp.Diagnostics.Append(u.r.raiseStorage(ctx, u.h, u.plan.StorageCeilingGiB, wait)...)
	return !u.resp.Diagnostics.HasError()
}

// writePoolMetadata sends the configured labels and taints that differ from
// the cluster's, in one PATCH of their own: the platform answers 422 to
// `nodePools` sent with any other field. It goes before a scale, so nodes a
// scale-up adds register with the new sets. An operation the cluster is
// still running is waited out first, as a scale waits.
func (u *clusterUpdate) writePoolMetadata(ctx context.Context) bool {
	if len(u.poolMetadata) == 0 {
		return true
	}
	if !u.confirm(ctx) {
		return false
	}
	entries, ok := u.poolMetadataEntriesOnceSettled(ctx)
	if !ok || len(entries) == 0 {
		return ok
	}
	u.queued = true
	// The write permit checks the entries against its own read.
	patchCtx := context.WithValue(ctx, clusterPoolMetadataPatchKey{}, entries)
	if _, sent := u.patch(patchCtx, "change the node pools' labels and taints", "node pool labels and taints update",
		k0rdent.ClusterUpdateRequest{NodePools: &entries}); !sent {
		return false
	}
	settled, err := u.r.observeClusterSettlement(ctx, u.h, "the cluster to apply its node pools' labels and taints",
		u.afterWrites(u.updateReader("node pool labels and taints poll")), clusterReadStates)
	if err != nil {
		var failed failedClusterWait
		if errors.As(err, &failed) || settled != nil && cluster.LifecycleState(*settled) == k0rdent.ClusterStateFailed {
			// An unconfirmed rollback settles failed. Record that, not the cluster from before the write.
			u.recordAfterFailedPoolMetadata(ctx)
		}
		addClusterWaitError(&u.resp.Diagnostics, "The cluster did not settle after its node pools' labels and taints changed",
			changeKeepsRunning, err)
		return false
	}
	kept, missing := poolMetadataUpdates(u.poolMetadata, *settled)
	if len(missing) != 0 {
		addUnreportedPoolsError(&u.resp.Diagnostics, missing, "after the change, so it can't be confirmed.")
		return false
	}
	if len(kept) != 0 {
		// State records what the platform reports, not the plan.
		u.recordAfterFailedPoolMetadata(ctx)
		u.resp.Diagnostics.AddError("The platform kept the node pools' previous labels or taints",
			fmt.Sprintf("Pools %s settled without the configured sets%s. Nothing else was changed after it. "+
				"Plan again to see the sets the platform reports, then fix the cause and apply again.",
				poolIDs(kept), operationOutcome(settled)))
		return false
	}
	return true
}

func operationOutcome(c *cluster.Observation) string {
	op := c.Operation
	if op == nil || op.Status == nil {
		return ""
	}
	out := fmt.Sprintf(": the operation reports %s", *op.Status)
	if op.Message != nil && *op.Message != "" {
		out += fmt.Sprintf(" (%s)", *op.Message)
	}
	return out
}
