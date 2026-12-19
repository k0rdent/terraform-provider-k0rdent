package provider

import (
	"cmp"
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/instancegroup"
)

// read reads the group into state. The held UID, when private state has one,
// is the UID a refresh expects in place of the prior state's.
func (g heldGroup) read(ctx context.Context, prior instanceGroupModel, mode instanceGroupReadMode) (instanceGroupModel, bool, diag.Diagnostics) {
	r, target := g.r, g.target
	got, diags := readObject(ctx, instanceGroupKind, r.reader(target, g.held.id))
	if got == nil {
		return instanceGroupModel{}, false, diags
	}
	// A different UID belongs to a replacement. Refresh drops the old row
	// without reading the replacement's configuration.
	want, gotUID := cmp.Or(g.held.uid, prior.UID.ValueString()), uidOf(got.Uid)
	if mode == groupRefresh && want != "" && gotUID != "" && want != gotUID {
		return instanceGroupSummary(*got), true, diags
	}
	if got.ClusterType == "" {
		diags.AddError("The instance group response omitted clusterType",
			"The provider cannot confirm which cluster type the instance group uses. Plan again when the API returns the resolved cluster type.")
		return prior, true, diags
	}
	var plannedPoolSizes map[string]int64
	if mode == groupCreateReadback || mode == groupUpdateReadback {
		plannedPoolSizes = instanceGroupPoolsFrom(ctx, prior.NodePool, &diags)
	}
	out, d := instanceGroupState(ctx, *got, prior, plannedPoolSizes)
	out.settlement = observedSettlement(instanceGroupStates, *got)
	out.observedGroup = got
	diags.Append(d...)
	out.VPC = types.StringNull()
	if uid := out.UID.ValueString(); uid != "" {
		out.VPC, d = g.readOwnedVPC(ctx, *got, uid, mode)
		diags.Append(d...)
	}
	if !diags.HasError() {
		out.VPC = holdVPCThroughTeardown(r.meta, target, releasedInputs(instanceGroupStates, *got), out.VPC, prior.VPC)
	}
	if !diags.HasError() && prior.ClusterType.IsNull() {
		out.ClusterType = importedClusterTypeRef(ctx, r.meta, target.region, out.ClusterType)
	}
	out.uid = out.UID.ValueString()
	return out, true, diags
}

func (g heldGroup) readOwnedVPC(ctx context.Context, got instancegroup.Group, uid string, mode instanceGroupReadMode) (types.String, diag.Diagnostics) {
	if mode == groupCreateReadback && got.State != nil && *got.State == k0rdent.InstanceGroupStateActive {
		return g.r.vpcAfterCreate(ctx, g.target, got, uid)
	}
	return ownedVPC(ctx, g.r.meta, g.target, k0rdent.VPCOwnerKindInstanceGroup, uid)
}

// heldInstanceGroup is what a create readback projects from got, without
// the VPC lookup, for a kept create that sends no request after its wait
// stops. `vpc` stays null until a refresh reads it.
func heldInstanceGroup(ctx context.Context, got instancegroup.Group, prior instanceGroupModel) (instanceGroupModel, diag.Diagnostics) {
	var diags diag.Diagnostics
	if got.ClusterType == "" {
		diags.AddError("The instance group response omitted clusterType", "The provider cannot confirm which cluster type the instance group uses.")
		return prior, diags
	}
	out, d := instanceGroupState(ctx, got, prior, instanceGroupPoolsFrom(ctx, prior.NodePool, &diags))
	diags.Append(d...)
	out.settlement = observedSettlement(instanceGroupStates, got)
	out.observedGroup = &got
	out.VPC = types.StringNull()
	out.uid = out.UID.ValueString()
	return out, diags
}

func (r *instanceGroupResource) vpcAfterCreate(ctx context.Context, target clusterTarget, group instancegroup.Group, uid string) (types.String, diag.Diagnostics) {
	out, diags := ownedVPC(ctx, r.meta, target, k0rdent.VPCOwnerKindInstanceGroup, uid)
	if !out.IsNull() || r.meta.Wait.OwnedVPCWindow <= 0 {
		return out, diags
	}

	expected, typeRead, failed := r.typeDeclaresVPCs(ctx, target.region, group)
	if typeRead && !expected {
		var warnings diag.Diagnostics
		warnings.Append(diags.Warnings()...)
		return out, warnings
	}
	if !typeRead && !diags.HasError() {
		addInstanceGroupTypeWarning(&diags, group.Id, failed, 1, errors.Is(context.Cause(ctx), context.Canceled))
		return out, diags
	}

	out, observed, lookups := ownedVPCAfterCreateObservedCount(ctx, ownedVPCLookup{
		meta: r.meta, target: target, ownerKind: instanceGroupKind, ownerID: group.Id, kind: k0rdent.VPCOwnerKindInstanceGroup, uid: uid,
	}, out, diags)
	if typeRead || !out.IsNull() {
		return out, observed
	}
	var withTypeWarning diag.Diagnostics
	interrupted := errors.Is(context.Cause(ctx), context.Canceled)
	addInstanceGroupTypeWarning(&withTypeWarning, group.Id, failed, lookups, interrupted)
	withTypeWarning.Append(observed...)
	return out, withTypeWarning
}

func addInstanceGroupTypeWarning(diags *diag.Diagnostics, groupID string, failed diag.Diagnostics, lookups int, interrupted bool) {
	unit := "lookups"
	if lookups == 1 {
		unit = "lookup"
	}
	progress := fmt.Sprintf("after %d VPC %s", lookups, unit)
	if lookups == 0 {
		progress = "before any VPC lookup finished"
	}
	detail := fmt.Sprintf("The instance group %q settled, but its bound ClusterType version couldn't be read, "+
		"so whether it owns a VPC couldn't be confirmed. The instance group is ready to use, and state keeps it with `vpc` null %s. Run apply again once the API lists the VPC: "+
		"it reads the VPC's id and creates anything that uses `vpc`. An empty list or a type without a VPC leaves it null.", groupID, progress)
	if interrupted {
		detail = fmt.Sprintf("The instance group %q settled, but its bound ClusterType version couldn't be read, "+
			"so whether it owns a VPC couldn't be confirmed because the post-create wait was interrupted %s. "+
			"The instance group is ready to use, and state keeps it with `vpc` null. Run apply again to check for the VPC. Only once the API lists it can Terraform create resources that use `vpc`. An empty list or a type without a VPC leaves it null.", groupID, progress)
	}
	for _, e := range failed.Errors() {
		detail += "\n\n" + e.Summary() + "\n\n" + e.Detail()
	}
	diags.AddWarning("The instance group's VPC couldn't be confirmed", detail)
}

func (r *instanceGroupResource) typeDeclaresVPCs(ctx context.Context, region string, group instancegroup.Group) (bool, bool, diag.Diagnostics) {
	typeID, versionID := refTypeAndVersion(group.ClusterType)
	id, err := uuid.Parse(versionID)
	if typeID == "" || err != nil {
		return false, false, nil
	}
	got, err := r.meta.clusterTypeScope().Client.GetClusterTypeVersion(ctx, region, typeID, id)
	if err != nil {
		var failed diag.Diagnostics
		addWaitError(&failed, "Could not read the instance group's version of the cluster type", err)
		return false, false, failed
	}
	return len(got.NetworkSchema.Vpcs) > 0, true, nil
}

func instanceGroupSummary(g instancegroup.Group) instanceGroupModel {
	return instanceGroupModel{
		ID:                  types.StringValue(g.Id),
		SelfLink:            stringOrNull(g.SelfLink),
		UID:                 uidValue(g.Uid),
		ClusterTypeResolved: types.StringValue(g.ClusterType),
		State:               enumOrNull(g.State),
		stateReason:         reasonString(g.StateReason),
	}
}

func instanceGroupState(ctx context.Context, g instancegroup.Group, prior instanceGroupModel, plannedPoolSizes map[string]int64) (instanceGroupModel, diag.Diagnostics) {
	var diags diag.Diagnostics

	md := prior.metadata().read(metadataAnswer{DisplayName: g.DisplayName, Description: g.Description})
	out := instanceGroupSummary(g)
	out.Region, out.Project, out.Timeouts = prior.Region, prior.Project, prior.Timeouts
	out.OnCreateTimeout = prior.OnCreateTimeout
	out.ReleaseInstances = prior.ReleaseInstances
	out.DisplayName, out.Description = md.DisplayName, md.Description
	out.SSHPublicKeysWO = types.MapNull(types.ListType{ElemType: types.StringType})
	sshAccess, d := sshAccessState(ctx, g.SshAccess, prior.SSHAccess)
	diags.Append(d...)
	out.SSHAccess, out.SSHAccessHeld = heldThroughTeardown(releasedInputs(instanceGroupStates, g),
		g.SshAccess == nil || len(*g.SshAccess) == 0, sshAccess, prior.SSHAccess)
	if out.SSHAccessHeld && out.State.ValueString() == string(k0rdent.InstanceGroupStateFailed) {
		diags.AddWarning(
			"The platform reports no SSH users on this failed instance group",
			fmt.Sprintf("%q is `failed` and the platform answers no SSH users for it, which is what a "+
				"delete whose teardown failed leaves. State keeps the configured `ssh_access` so a "+
				"destroy can run again. If the group is meant to stay, only the platform's record of "+
				"those users is gone: SSH access is set when a host is provisioned and isn't removed "+
				"from a running one, so its hosts may still take their keys. To revoke them, destroy "+
				"the group or replace it with `terraform apply -replace=<address>`. Removing `ssh_access` from "+
				"the configuration only records that state has none, and changes nothing on the hosts.", out.ID.ValueString()),
		)
	}

	out.ClusterType = out.ClusterTypeResolved
	if configured := prior.ClusterType.ValueString(); configured != "" &&
		clusterTypeRefEquivalent(configured, out.ClusterTypeResolved.ValueString()) != refMismatch {
		out.ClusterType = prior.ClusterType
	}

	sizes := instanceGroupPoolSizes(g, plannedPoolSizes)
	keepKnown := !prior.NodePool.IsNull() && !prior.NodePool.IsUnknown()
	if sizes == nil && keepKnown {
		out.NodePool = prior.NodePool
		diags.AddWarning(
			"The platform did not report the node pools",
			fmt.Sprintf("`getInstanceGroup` returned %q with no `nodePools`. The known pools "+
				"are kept in state.", out.ID.ValueString()),
		)
		return out, diags
	}
	// The platform creates every pool on the ClusterType, so only the pools state holds are kept. An import takes all.
	known := prior.NodePool.Elements()
	pools := map[string]instanceGroupPoolModel{}
	for name, size := range sizes {
		if _, ok := known[name]; ok || !keepKnown {
			pools[name] = instanceGroupPoolModel{Size: types.Int64Value(size)}
		}
	}

	m, d := types.MapValueFrom(ctx, instanceGroupPoolObjectType(), pools)
	diags.Append(d...)
	out.NodePool = m

	return out, diags
}

func instanceGroupPoolSizes(group instancegroup.Group, plannedSizes map[string]int64) map[string]int64 {
	sizes := group.DesiredPoolSizes()
	for _, pool := range group.PoolSizeMismatches() {
		// A write response must preserve a known planned size that the API
		// accepted. Refresh can then report the shortfall as drift.
		if size, planned := plannedSizes[pool.Pool]; planned && size == pool.Desired {
			continue
		}
		sizes[pool.Pool] = min(pool.Desired, pool.Held)
	}
	return sizes
}
