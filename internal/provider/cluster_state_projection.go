package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

type clusterAnswerProjection struct {
	phase   string
	action  apiCall
	waitVPC bool
}

func (r *clusterResource) projectAnswer(ctx context.Context, a clusterAnswer, prior clusterModel, projection clusterAnswerProjection, private privateWriter) (clusterModel, bool, diag.Diagnostics) {
	var diags diag.Diagnostics
	switch a.kind {
	case clusterGone:
		return clusterModel{}, false, nil
	case clusterUnreadable:
		addAPIError(&diags, projection.action, a.response, a.raw, a.transport)
		return clusterModel{}, false, diags
	case clusterAnother, clusterNoUID:
		diags.AddError("Could not confirm the cluster's identity", a.identityError(ctx, projection.phase).Error())
		return clusterModel{}, true, diags
	}
	got, diags := r.model(ctx, clusterObservationAt{a.target, a.cluster}, prior, projection.waitVPC, private)
	return got, true, diags
}

// clusterObservationAt pairs a cluster observation with the scope of its read.
type clusterObservationAt struct {
	target clusterTarget
	value  *cluster.Observation
}

func (r *clusterResource) model(ctx context.Context, observation clusterObservationAt, prior clusterModel, waitVPC bool, private privateWriter) (clusterModel, diag.Diagnostics) {
	target, c := observation.target, *observation.value
	out, diags := r.heldClusterModel(ctx, c, prior, private)
	if out.KubernetesVersion.IsNull() {
		out.KubernetesVersion = boundKubernetesVersion(behavior.WithoutFinalAnswers(ctx), r.meta, target.region, out.ClusterTypeResolved.ValueString(), &diags)
	}
	if uid := out.UID.ValueString(); uid != "" {
		var d diag.Diagnostics
		if waitVPC && cluster.LifecycleState(c) == k0rdent.ClusterStateActive {
			out.VPC, d = ownedVPCAfterCreate(ctx, ownedVPCLookup{
				meta: r.meta, target: target, ownerKind: nameCluster, ownerID: c.Id, kind: k0rdent.VPCOwnerKindCluster, uid: uid,
			})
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

// heldClusterModel is what model projects from c alone, with no request: it
// leaves `vpc` null, and `kubernetes_version` null unless prior already holds
// it for the same bound version. A create that stops records from it when it
// can't read those.
func (r *clusterResource) heldClusterModel(ctx context.Context, c cluster.Observation, prior clusterModel, private privateWriter) (clusterModel, diag.Diagnostics) {
	out, diags := clusterObservationStateFrom(ctx, c, prior, r.meta.defaultTags())
	diags.Append(recordHostedControlPlane(ctx, private, c.ControlPlane)...)
	diags.Append(recordRunningOperation(ctx, private, c)...)
	out.KubernetesVersion = types.StringNull()
	if resolved := out.ClusterTypeResolved.ValueString(); resolved != "" &&
		prior.ClusterTypeResolved.ValueString() == resolved && !prior.KubernetesVersion.IsUnknown() && !prior.KubernetesVersion.IsNull() {
		out.KubernetesVersion = prior.KubernetesVersion
	}
	out.failed.Reason, out.failed.Detail = reasonString(c.StateReason), clusterReadStates.detail(c)
	out.VPC = types.StringNull()
	out.uid = out.UID.ValueString()
	return out, diags
}

func clusterObservationStateFrom(ctx context.Context, c cluster.Observation, prior clusterModel, defaults defaultTags) (clusterModel, diag.Diagnostics) {
	md, diags := prior.metadata().readTagged(c.DisplayName, c.Description, tagAnswerOfRequired(c.Tags), defaults)
	ca, caErr := clusterCACertificateOf(c.ControlPlane)
	if caErr != nil {
		diags.AddError("Invalid cluster CA certificate", caErr.Error())
	}

	out := clusterModel{
		OnDestroyBusy:   prior.OnDestroyBusy,
		OnFailed:        prior.OnFailed,
		OnCreateTimeout: prior.OnCreateTimeout,
		AdoptUID:        prior.AdoptUID,

		OwnedCreateTokenDigest: ownershipDigestValue{knownOrNull(prior.OwnedCreateTokenDigest.StringValue)},

		ID:                types.StringValue(c.Id),
		Region:            prior.Region,
		Timeouts:          prior.Timeouts,
		SSHAccess:         clusterSSHAccessState(prior.SSHAccess),
		SSHPublicKeysWO:   types.MapNull(types.ListType{ElemType: types.StringType}),
		CreateToken:       types.StringNull(),
		AdoptOnly:         prior.AdoptOnly,
		Project:           prior.Project,
		DisplayName:       md.DisplayName,
		Description:       md.Description,
		Tags:              md.Tags,
		TagsAll:           md.TagsAll,
		SelfLink:          stringOrNull(c.SelfLink),
		UID:               uidValue(c.Uid),
		CreateTokenDigest: knownOrNull(prior.CreateTokenDigest),
		TakeoverShrink:    knownOrNull(prior.TakeoverShrink),
		DoubtfulCreate:    knownOrNull(prior.DoubtfulCreate),
		APIEndpoint:       apiEndpointOf(c.ControlPlane),

		ClusterCACertificate: ca,

		State:     enumOrNull(c.State),
		NodeCount: types.Int64Null(),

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

	out.NodeCount = types.Int64Value(c.SettledSizes().Total)
	settled, d := reportedNodePools(ctx, c)
	diags.Append(d...)

	keep := settled
	if !prior.NodePool.IsNull() && !prior.NodePool.IsUnknown() {
		var known map[string]clusterNodePoolModel
		diags.Append(prior.NodePool.ElementsAs(ctx, &known, false)...)
		keep = map[string]clusterNodePoolModel{}
		for id, priorPool := range known {
			if pool, ok := settled[id]; ok {
				// `taints` reads the platform's set only where the configuration
				// wrote it, so a change made elsewhere is drift there alone.
				if hasKnownValue(priorPool.Taints) {
					pool.Taints = nullToEmptyList(pool.EffectiveTaints)
				}
				keep[id] = samePoolMetadataForm(ctx, pool, priorPool)
			} else {
				keep[id] = clusterPoolWithoutUnknownMetadata(priorPool)
				diags.AddWarning(
					"The platform omitted a configured node pool",
					fmt.Sprintf("`node_pool[%q]` is in the configuration for %q but the platform "+
						"omitted that pool from its response. Check the pool ID against the bound ClusterType "+
						"version.", id, out.ID.ValueString()),
				)
			}
		}
	}

	m, d := types.MapValueFrom(ctx, clusterNodePoolObjectType(), keep)
	diags.Append(d...)
	out.NodePool = m

	sg, d := types.ListValueFrom(ctx, types.StringType, append([]string{}, c.SecurityGroups...))
	diags.Append(d...)
	out.SecurityGroups = sg
	out.StorageCeilingGiB = storageCeilingFrom(c.Storage)

	return out, diags
}

// reportedNodePools is each pool c reports, by ID, as `node_pool` holds one.
// It reads nothing else of c, so another field the provider can't decode
// doesn't cost the pools their sets.
func reportedNodePools(ctx context.Context, c cluster.Observation) (map[string]clusterNodePoolModel, diag.Diagnostics) {
	var diags diag.Diagnostics
	pools := map[string]clusterNodePoolModel{}
	for _, p := range c.NodePools {
		pool, d := clusterNodePoolFromAPI(ctx, p)
		diags.Append(d...)
		pools[p.Id] = pool
	}
	return pools, diags
}

var deferredPoolMetadataKey = privateKey[bool]{"deferred_pool_metadata", "deferred cluster pool metadata"}

// Refresh publishes the projected pool metadata and retires any deferral left
// by an earlier refresh or a refused apply.
func clearDeferredPoolMetadata(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	deferred, _ := deferredPoolMetadataKey.get(ctx, req.Private)
	if deferred {
		resp.Diagnostics.Append(deferredPoolMetadataKey.clear(ctx, resp.Private)...)
	}
}

func retainLegacyPoolMetadata(ctx context.Context, prior, observed clusterModel, state *tfsdk.State, diags *diag.Diagnostics) bool {
	match := clusterTypeRefEquivalent(boundRef(prior), boundRef(observed))
	if match != refIdentical && match != refSameOrigin {
		return false
	}
	// A sparse reply can still leave metadata to record on a later apply.
	pending := false
	previous := prior.NodePool.Elements()
	for id, value := range observed.NodePool.Elements() {
		before, managed := previous[id].(types.Object)
		after, projected := value.(types.Object)
		if !managed || !projected || !hasKnownValue(before) || !hasKnownValue(after) {
			continue
		}
		old, live := before.Attributes(), after.Attributes()
		pool := path.Root(nameNodePool).AtMapKey(id)
		for _, name := range []string{nameLabels, nameEffectiveTaints} {
			if old[name].IsNull() {
				pending = true
				if !live[name].IsNull() {
					diags.Append(state.SetAttribute(ctx, pool.AtName(name), old[name])...)
				}
			}
		}
	}
	return pending
}

func clusterPoolWithoutUnknownMetadata(pool clusterNodePoolModel) clusterNodePoolModel {
	if pool.Labels.IsUnknown() {
		pool.Labels = types.MapNull(types.StringType)
	}
	if pool.EffectiveTaints.IsUnknown() {
		pool.EffectiveTaints = types.ListNull(nodeTaintObjectType())
	}
	if pool.Taints.IsUnknown() {
		pool.Taints = types.ListNull(nodeTaintObjectType())
	}
	return pool
}
