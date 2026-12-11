package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

func (r *clusterResource) projectAnswer(ctx context.Context, target clusterTarget, a clusterAnswer, prior clusterModel, phase string, action apiCall, waitVPC bool) (clusterModel, bool, diag.Diagnostics) {
	var diags diag.Diagnostics
	switch a.kind {
	case clusterGone:
		return clusterModel{}, false, nil
	case clusterUnreadable:
		addAPIError(&diags, action, a.response, a.raw, a.transport)
		return clusterModel{}, false, diags
	case clusterAnother, clusterNoUID:
		diags.AddError("Could not confirm the cluster's identity", a.identityError(ctx, phase).Error())
		return clusterModel{}, true, diags
	}
	got, diags := r.model(ctx, target, *a.cluster, prior, waitVPC)
	return got, true, diags
}

func (r *clusterResource) model(ctx context.Context, target clusterTarget, c cluster.Observation, prior clusterModel, waitVPC bool) (clusterModel, diag.Diagnostics) {
	out, diags := clusterObservationStateFrom(ctx, c, prior, r.meta.defaultTags())
	if resolved := out.ClusterTypeResolved.ValueString(); resolved != "" &&
		prior.ClusterTypeResolved.ValueString() == resolved && !prior.KubernetesVersion.IsUnknown() && !prior.KubernetesVersion.IsNull() {
		out.KubernetesVersion = prior.KubernetesVersion
	} else {
		out.KubernetesVersion = boundKubernetesVersion(ctx, r.meta, target.region, resolved, &diags)
	}
	out.failed.Reason, out.failed.Detail = reasonString(c.StateReason), clusterReadStates.detail(c)
	out.VPC = types.StringNull()
	if uid := out.UID.ValueString(); uid != "" {
		out.uid = uid
		var d diag.Diagnostics
		if waitVPC && cluster.LifecycleState(c) == k0rdent.ClusterStateActive {
			out.VPC, d = ownedVPCAfterCreate(ctx, r.meta, target, nameCluster, c.Id, k0rdent.VPCOwnerKindCluster, uid)
		} else {
			out.VPC, d = ownedVPC(ctx, r.meta, target, k0rdent.VPCOwnerKindCluster, uid)
		}
		diags.Append(d...)
	}
	if !diags.HasError() {
		out.VPC = holdVPCThroughTeardown(r.meta, target, releasedInputs(clusterReadStates, c), out.VPC, prior.VPC)
	}
	return out, diags
}

func ownedVPCAfterCreate(ctx context.Context, meta *Meta, target clusterTarget, ownerKind, ownerID string, kind k0rdent.VPCOwnerKind, uid string) (types.String, diag.Diagnostics) {
	window := meta.Wait.OwnedVPCWindow
	if window <= 0 {
		return ownedVPC(ctx, meta, target, kind, uid)
	}
	window = min(window, DefaultOwnedVPCWindow)
	ctx, cancel := context.WithTimeout(ctx, window)
	defer cancel()

	interval := meta.Wait.OwnedVPCInterval
	if interval <= 0 {
		interval = DefaultOwnedVPCInterval
	}
	interval = min(interval, DefaultOwnedVPCMaxInterval)

	var diags diag.Diagnostics
	var out types.String
	for {
		var d diag.Diagnostics
		out, d = ownedVPC(ctx, meta, target, kind, uid)
		if ctx.Err() == nil {
			diags.Append(d...)
			if d.HasError() || !out.IsNull() {
				return out, diags
			}
		}
		if sleepOrCancel(ctx, interval) != nil {
			break
		}
		interval = min(interval*2, DefaultOwnedVPCMaxInterval)
	}

	diags.AddWarning(
		fmt.Sprintf("The %s's VPC was not visible after create", ownerKind),
		fmt.Sprintf("The %s %q settled, but its owned VPC was still not listed when the post-create "+
			"wait ended. The %s is ready to use, and state keeps it with `vpc` null. Run apply again: "+
			"it reads the VPC's id and creates anything that uses `vpc`.", ownerKind, ownerID, ownerKind),
	)
	return types.StringNull(), diags
}

func clusterStateFrom(ctx context.Context, c k0rdent.Cluster, prior clusterModel, defaults defaultTags) (clusterModel, diag.Diagnostics) {
	return clusterObservationStateFrom(ctx, cluster.FromWire(c), prior, defaults)
}

func clusterObservationStateFrom(ctx context.Context, c cluster.Observation, prior clusterModel, defaults defaultTags) (clusterModel, diag.Diagnostics) {
	tags, diags := tagAnswerOfRequired(c.Tags).forResource(prior.Tags)
	md := prior.metadata().read(metadataAnswer{DisplayName: c.DisplayName, Description: c.Description, Tags: tags, Defaults: defaults})

	out := clusterModel{
		OnDestroyBusy:   prior.OnDestroyBusy,
		OnFailed:        prior.OnFailed,
		OnCreateTimeout: prior.OnCreateTimeout,

		ID:              types.StringValue(c.Id),
		Region:          prior.Region,
		Timeouts:        prior.Timeouts,
		SSHAccess:       clusterSSHAccessState(prior.SSHAccess),
		SSHPublicKeysWO: types.MapNull(types.ListType{ElemType: types.StringType}),
		CreateToken:     types.StringNull(),
		AdoptOnly:       prior.AdoptOnly,
		Project:         prior.Project,
		DisplayName:     md.DisplayName,
		Description:     md.Description,
		Tags:            md.Tags,
		TagsAll:         md.TagsAll,
		SelfLink:        stringOrNull(c.SelfLink),
		UID:             uidValue(c.Uid),
		APIEndpoint:     apiEndpointOf(c.ControlPlane),
		State:           enumOrNull(c.State),

		createToken: createTokenOf(presentMap(c.Tags)),
	}
	returned := deref(c.ClusterType)
	out.ClusterTypeResolved = types.StringValue(returned)
	configured := prior.ClusterType.ValueString()
	switch {
	case configured == "":
		out.ClusterType = types.StringValue(returned)
	case returned == "":
		out.ClusterType = prior.ClusterType
		diags.AddWarning(
			"The cluster did not report a cluster type",
			fmt.Sprintf("`getCluster` returned no `clusterType` for %q. The configured value is kept "+
				"in state. The contract marks the field required and also describes it as omitted "+
				"for clusters that predate the ClusterType binding, so this may be either.", out.ID.ValueString()),
		)
	case clusterTypeRefEquivalent(configured, returned) != refMismatch:
		out.ClusterType = prior.ClusterType
	default:
		out.ClusterType = types.StringValue(returned)
	}

	settled := c.SettledSizes()
	out.NodeCount = types.Int64Value(settled.Total)

	keep := settled.ByID
	if !prior.NodePool.IsNull() && !prior.NodePool.IsUnknown() {
		known, d := clusterPoolSizes(ctx, prior.NodePool)
		diags.Append(d...)
		keep = map[string]int64{}
		for id := range known {
			if count, ok := settled.ByID[id]; ok {
				keep[id] = count
			} else {
				keep[id] = known[id]
				diags.AddWarning(
					"A configured node pool is not on the cluster",
					fmt.Sprintf("`node_pool[%q]` is in the configuration for %q but the platform "+
						"reports no pool with that id. Pool ids come from the bound ClusterType "+
						"version.", id, out.ID.ValueString()),
				)
			}
		}
	}

	pools := map[string]clusterNodePoolModel{}
	for id, count := range keep {
		pools[id] = clusterNodePoolModel{NodeCount: types.Int64Value(count)}
	}
	m, d := types.MapValueFrom(ctx, clusterNodePoolObjectType(), pools)
	diags.Append(d...)
	out.NodePool = m

	sg, d := types.ListValueFrom(ctx, types.StringType, append([]string{}, c.SecurityGroups...))
	diags.Append(d...)
	out.SecurityGroups = sg
	out.StorageCeilingGiB = storageCeilingFrom(c.Storage)

	return out, diags
}
