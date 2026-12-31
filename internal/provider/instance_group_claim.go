package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/instancegroup"
)

// groupClaim takes over the instance group that `adopt_uid` names. A group has
// no tags, so nothing else can prove it.
type groupClaim struct {
	r      *instanceGroupResource
	target clusterTarget
	key    createKey
	plan   instanceGroupModel
	users  *[]k0rdent.SshUser
	state  tfsdk.State
}

func (c groupClaim) reader(made createdAs) stateRead[instancegroup.Group] {
	return claimedCreateReader(c.r.reader(c.target, made.id), c.key, made, func(g *instancegroup.Group) (string, string, string) {
		return g.Id, uidOf(g.Uid), ""
	})
}

// read projects the group using the sizes returned by the platform.
func (c groupClaim) read(ctx context.Context, made createdAs) (instanceGroupModel, diag.Diagnostics) {
	held := c.r.group(c.target, deleteIdentity{id: made.id, uid: made.uid})
	got, found, ds := held.read(ctx, c.plan, groupRefresh)
	if !ds.HasError() && (!found || !matchesClaimedCreate(c.key, made, got.ID.ValueString(), got.UID.ValueString(), "")) {
		ds.AddError("The claimed instance group changed", "The instance group no longer has the UID in `adopt_uid`."+planAgain)
	}
	got.SSHAccess = sshAccessWithoutUnknownCredentials(ctx, got.SSHAccess, &ds)
	return got, ds
}

func (c groupClaim) fixedSettings(ctx context.Context, have instanceGroupModel) []fixedSetting {
	settings := []fixedSetting{{path.Root(nameClusterType),
		clusterTypeRefEquivalent(c.plan.ClusterType.ValueString(), have.ClusterTypeResolved.ValueString()) != refMismatch}}
	if have.observedGroup == nil || c.plan.SSHAccess.IsNull() {
		return settings
	}
	keys := clusterResource{resourceConfig: c.r.resourceConfig}
	same, _ := keys.claimSSHMatches(ctx, derefOrNil(have.observedGroup.SshAccess), derefOrNil(c.users))
	return append(settings, fixedSetting{path.Root(nameSSHAccess), same})
}

func (c groupClaim) differs(ctx context.Context, have instanceGroupModel) diag.Diagnostics {
	_, changed, ds := c.plan.metadata().takeover(ctx, have.metadata())
	refuseDifferentSettings(&ds, instanceGroupKind, c.fixedSettings(ctx, have)...)
	if changed || !c.plan.NodePool.IsUnknown() && !c.plan.NodePool.Equal(have.NodePool) {
		ds.AddError("The claimed instance group did not reach the planned settings",
			"The platform still reports another size, name or description after the update.")
	}
	return ds
}

// finish sends the group the changes that are still open, as an update would.
func (c groupClaim) finish(ctx context.Context, made createdAs) diag.Diagnostics {
	prior, ds := c.read(ctx, made)
	if ds.HasError() {
		return ds
	}
	refuseDifferentSettings(&ds, instanceGroupKind, c.fixedSettings(ctx, prior)...)
	md, changed, d := c.plan.metadata().takeover(ctx, prior.metadata())
	ds.Append(d...)
	ctx, cancel := withTimeout(ctx, c.plan.Timeouts.Update, c.r.meta.Wait.Timeout, &ds)
	defer cancel()
	if ds.HasError() {
		return ds
	}
	// Keep the update's intermediate results out of the create's response.
	resp := &resource.UpdateResponse{State: c.state, Diagnostics: ds}
	update := scopedUpdate[instanceGroupModel]{ctx: ctx, plan: c.plan, prior: prior, observed: prior, target: c.target, metadata: md, changed: changed}
	held := c.r.group(c.target, deleteIdentity{id: made.id, uid: made.uid})
	groupUpdate{scopedUpdate: update, group: held, resp: resp, takeover: true}.updateGroupSizeAndMetadata()
	if resp.Diagnostics.HasError() {
		warnClaimRetry(&resp.Diagnostics)
		return resp.Diagnostics
	}
	if err := instanceGroupStates.awaitSettled(ctx, c.r.meta.Wait, waitForGroupSettlement, c.reader(made)); err != nil {
		addWaitError(&resp.Diagnostics, groupSettlementFailed, err)
		warnClaimRetry(&resp.Diagnostics)
	}
	return resp.Diagnostics
}
