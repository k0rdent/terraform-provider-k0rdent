package provider

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/mapvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/setvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/mapplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/setplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func (r *instanceGroupResource) warnDivergedPools(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	planned, prior, known := groupPoolAttributes(ctx, req.Plan, req.State)
	if !known {
		return
	}
	want, have, diags := groupPoolCounts(ctx, planned, prior)
	if diags.HasError() {
		return
	}
	grown, shrank := retainedPoolChanges(want, have)
	if shrank || len(grown) == 0 {
		return
	}

	state, target, ok := existingGroupForPoolPlan(ctx, req.State, req.Plan, r.meta)
	if !ok {
		return
	}
	// Advisory only: the apply reports a failed read or a refused scale itself.
	got, answer, raw, err := r.reader(target, state.ID.ValueString())(ctx)
	if err != nil || got == nil || got.NodePools == nil {
		tflog.Debug(ctx, "could not read the instance group's pools before planning a scale",
			withRequestID(map[string]any{nameInstanceGroup: state.ID.ValueString()}, answer, raw))
		return
	}
	for _, pool := range got.PoolSizeMismatches() {
		if _, growing := grown[pool.Pool]; !growing {
			continue
		}
		resp.Diagnostics.AddAttributeWarning(path.Root(nameNodePool).AtMapKey(pool.Pool),
			fmt.Sprintf("Pool %q cannot be scaled until its desired size is corrected", pool.Pool),
			fmt.Sprintf("The platform says this pool asks for %d hosts and holds %d, usually after a scale "+
				"that could not find hosts. It refuses to scale a pool in that state (POOL_COUNT_MISMATCH), "+
				"so this apply will fail at the scale.\n\nThe correction is a scale naming %d, which records "+
				"what the pool holds and provisions nothing. This provider does not send it, because a size "+
				"below the one in state plans a replacement. Send it outside Terraform, run "+
				"`terraform apply -refresh-only`, then plan again.", pool.Desired, pool.Held, pool.Held))
	}
}

func (r *instanceGroupResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Version: stateHistories[instanceGroupResourceSuffix].version(),
		MarkdownDescription: "A group of bare hosts provisioned from a ClusterType's node pools, without a " +
			"Kubernetes control plane.\n\nRequires `region` and `project`, on the provider " +
			"block or on this resource.\n\n" +
			"An interrupted replacement may finish creating the group after Terraform exits. " +
			"If the next plan proposes create for the same ID, it warns when the group already exists. " +
			"Check that the existing group belongs to this configuration, then run the import command " +
			"from the warning before applying again. If another configuration manages the group, " +
			"choose a different ID.",
		Blocks: map[string]schema.Block{
			nameTimeouts: hardwareTimeouts(ctx),
		},
		Attributes: map[string]schema.Attribute{
			nameRegion:  regionAttribute(),
			nameProject: projectAttribute(),
			"id":        hardwareIDAttribute("Instance group"),
			"uid":       uidAttribute(instanceGroupKind),
			nameClusterType: schema.StringAttribute{
				Required: true,
				MarkdownDescription: "Reference to the ClusterType version whose node pools describe the hardware " +
					"to provision. The `/versions/{id}` segment is optional. " +
					"See `cluster_type_resolved`, and the note on the `kubernetes_cluster` " +
					"resource's equivalent attribute." +
					knownGap("Tenants can't inspect the hardware or image behind a ClusterType's machine types. "+
						"To choose particular hardware, use a ClusterType named by an operator."),
				PlanModifiers: []planmodifier.String{clusterTypeRefReplacement()},
				Validators:    []validator.String{clusterTypeRefForm},
			},
			"cluster_type_resolved": schema.StringAttribute{
				Computed: true,
				MarkdownDescription: "The `clusterType` value the platform returned, verbatim. " +
					"It can be a relative path or an absolute URI, so it can differ in form from " +
					"`cluster_type` while naming the same version.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			nameDisplayName: schema.StringAttribute{
				Optional:            true,
				MarkdownDescription: "Human-friendly name. One of only two mutable fields on this resource.",
			},
			nameDescription: schema.StringAttribute{
				Optional:            true,
				MarkdownDescription: "Free-form description. The other mutable field.",
			},
			nameNodePool: schema.MapNestedAttribute{
				Optional: true,
				Computed: true,
				MarkdownDescription: "Host counts per pool, keyed by the ClusterType node pool's id.\n\nAs on a cluster, this is a " +
					"**sparse override set**, not the full pool list. The platform creates every pool on the bound " +
					"ClusterType version, using each pool's default size where this map does not name it. Only the " +
					"pools named here are in state and drift-checked. The `" +
					ResourceName(instanceGroupDataSourceSuffix) +
					"` data source's `node_pools` lists them all.\n\nGrowing a pool scales in place. **Shrinking a " +
					"pool replaces the whole group**, because the API implements scale up only and rejects " +
					"everything else on this field with `409 CONFLICT_IMMUTABLE`. The plan compares a newly listed " +
					"pool with its size on the platform. An unchanged size sends nothing. A larger size scales the " +
					"pool, and a smaller size replaces the group. A pool the group doesn't have fails the plan. " +
					"Removing a pool from this map stops managing it and leaves it on the group. An import reads " +
					"every pool, so a configuration that names fewer plans an update that drops the rest from " +
					"state.\n\nA scale waits, within the `update` timeout, while another operation on the group " +
					"finishes or its quota accounting settles. The platform can't scale a pool when its desired " +
					"size differs from the hosts it holds. A plan that grows the pool warns before the apply fails." +
					knownGap("The platform exposes the machine type by name only. "+
						"To choose a pool for its hardware, write the pool ID as a literal."),
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						"size": schema.Int64Attribute{
							Required:            true,
							MarkdownDescription: "Number of hosts to provision in this pool.",
							Validators:          []validator.Int64{int64validator.Between(0, math.MaxInt32)},
						},
					},
				},
				Validators: []validator.Map{
					describedMap{mapvalidator.SizeAtLeast(1), "must name at least one pool"},
					poolKeys(),
				},
				PlanModifiers: []planmodifier.Map{
					mapplanmodifier.UseStateForUnknown(),
					mapplanmodifier.RequiresReplaceIf(
						instanceGroupPoolsRequireReplace,
						"replaced when a pool shrinks, and scaled in place when a pool grows",
						"replaced when a pool shrinks, and scaled in place when a pool grows",
					),
				},
			},
			nameSSHAccess: schema.SetNestedAttribute{
				Optional: true,
				Computed: true,
				MarkdownDescription: "Linux users written onto every host in the group when it is provisioned, " +
					"each with the public keys allowed to log in as that user. Up to " +
					fmt.Sprint(k0rdent.InstanceGroupCreateRequestSshAccessMaxItems) + " users. Only public keys " +
					"go here. The contract says the platform never stores or generates a private key.\n\n" +
					"Set it on a create. A group with no SSH keys can fail with `INVALID_CONFIGURATION`. A " +
					"user's keys can go in `ssh_public_keys_wo` in place of its `ssh_public_keys`, so an import " +
					"with the same configuration plans clean.\n\n" +
					"Left out, it's read from the platform and changes nothing, so an import without it plans " +
					"clean. **Changing it replaces the whole group**, unless it's empty and the " +
					"platform already reports no users. The platform returns the users sorted " +
					"by username, so the order they are written in here makes no difference.",
				Validators: []validator.Set{setvalidator.SizeAtMost(k0rdent.InstanceGroupCreateRequestSshAccessMaxItems)},
				PlanModifiers: []planmodifier.Set{setplanmodifier.UseStateForUnknown(), keepRefsByUsername, setplanmodifier.RequiresReplaceIf(sshAccessRequiresReplace,
					"replaced when it changes, unless the platform already reports none and none is configured",
					"replaced when it changes, unless the platform already reports none and none is configured")},
				NestedObject: sshUserNestedObject(),
			},
			nameSSHPublicKeysWO: sshPublicKeysWOAttribute(),
			nameState: schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: descLifecycleState,
			},
			nameSelfLink: schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "Platform-defined reference to this instance group.",
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"vpc": schema.StringAttribute{
				Computed: true,
				MarkdownDescription: "Id of the VPC this instance group brought with it. Name the VPC through this attribute. " +
					"When the bound ClusterType version declares VPCs and create reaches `active`, the provider waits up to 2 minutes, " +
					"within the create timeout, for the platform to list the VPC. If it still isn't listed, the apply " +
					"keeps the instance group with this attribute null and warns, and the next apply reads it. " +
					"A data source can leave the ID unknown at plan time. This attribute stays known during an update, " +
					"so dependent peerings and security group bindings avoid replacement. A peering takes it as " +
					"`vpc`, and a peering in this project that " +
					"points at it takes it as `remote_vpc`.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
		},
	}
	declareReplacementGuard(&resp.Schema, instanceGroupTenantState)
}

func (r *instanceGroupResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.meta = configureMeta(req.ProviderData, &resp.Diagnostics)
}

func (r *instanceGroupResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	defer guardPlan(ctx, r, instanceGroupTenantState, req, resp)
	modifyScopePlan(ctx, r.meta, req, resp)
	if resp.Diagnostics.HasError() {
		return
	}
	refuseClusterTypeRegionMove(ctx, resp.Plan, &resp.Diagnostics, instanceGroupKind)
	checkConfiguredKeys(ctx, req, &resp.Diagnostics)
	planNoUsersWhenLeftOut(ctx, req, resp)

	if req.State.Raw.IsNull() || req.Plan.Raw.IsNull() {
		return
	}
	planNoChangeOverUnreadAttributes(req, resp)
	planResume(ctx, req, resp)
	replaceOnChangedKeys(ctx, req, resp)
	if sameButOptIn(resp.Plan.Raw, req.State.Raw) {
		return
	}
	planSettledState(ctx, instanceGroupStates.settle, req, resp)
	r.planAddedPools(ctx, req, resp)
	r.warnDivergedPools(ctx, req, resp)
}

// If the group can't be read here, the apply reads it again and decides there.
func (r *instanceGroupResource) planAddedPools(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	planned, prior, known := groupPoolAttributes(ctx, resp.Plan, req.State)
	if !known || planned.IsNull() || planned.IsUnknown() {
		return
	}
	wanted := planned.Elements()
	added := addedPoolIDs(wanted, prior.Elements())
	if len(added) == 0 {
		return
	}
	state, target, ok := existingGroupForPoolPlan(ctx, req.State, resp.Plan, r.meta)
	if !ok {
		return
	}
	held, err := r.platformPools(ctx, target, state.ID.ValueString())
	if err != nil {
		tflog.Debug(ctx, "could not read the instance group's pools to plan an added pool",
			map[string]any{nameInstanceGroup: state.ID.ValueString(), nameError: redactDiagnosticText(err.Error())})
		return
	}
	for _, id := range added {
		current, ok := held[id]
		if !ok {
			addNoPoolError(&resp.Diagnostics, state.ID.ValueString(), id, held)
			continue
		}
		if size, known := poolSize(wanted[id]); known && size < current {
			resp.RequiresReplace = append(resp.RequiresReplace, path.Root(nameNodePool))
			return
		}
	}
}

func groupPoolAttributes(ctx context.Context, plan tfsdk.Plan, state tfsdk.State) (planned, prior types.Map, known bool) {
	pools := path.Root(nameNodePool)
	if plan.GetAttribute(ctx, pools, &planned).HasError() || state.GetAttribute(ctx, pools, &prior).HasError() {
		return planned, prior, false
	}
	return planned, prior, true
}

func groupPoolCounts(ctx context.Context, planned, prior types.Map) (want, have map[string]int64, diags diag.Diagnostics) {
	want = instanceGroupPoolsFrom(ctx, planned, &diags)
	have = instanceGroupPoolsFrom(ctx, prior, &diags)
	return want, have, diags
}

func retainedPoolChanges(want, have map[string]int64) (grown map[string]int64, shrank bool) {
	grown = make(map[string]int64)
	for id, size := range want {
		current, known := have[id]
		if !known || size == current {
			continue
		}
		if size < current {
			shrank = true
			continue
		}
		grown[id] = size
	}
	return grown, shrank
}

func existingGroupForPoolPlan(ctx context.Context, prior tfsdk.State, next tfsdk.Plan, meta *Meta) (instanceGroupModel, clusterTarget, bool) {
	var state, plan instanceGroupModel
	var scratch diag.Diagnostics
	if prior.Get(ctx, &state).HasError() || next.Get(ctx, &plan).HasError() || replacedOtherwise(plan, state) {
		return state, clusterTarget{}, false
	}
	target, ok := resolveScope(meta, state.Region, state.Project, &scratch)
	return state, target, ok
}

func addedPoolIDs[W, H any](want map[string]W, have map[string]H) []string {
	var added []string
	for _, id := range sortedKeys(want) {
		if _, known := have[id]; !known {
			added = append(added, id)
		}
	}
	return added
}

func addNoPoolError(diags *diag.Diagnostics, group, pool string, held map[string]int64) {
	diags.AddAttributeError(path.Root(nameNodePool).AtMapKey(pool),
		fmt.Sprintf("Instance group %q has no pool %q", group, pool),
		fmt.Sprintf("The platform reports the pools %s on this group, so it has nothing to scale "+
			"under this id. Pool ids come from the bound ClusterType version. Fix the id in "+
			"`node_pool`, or remove it.", quoteEach(sortedKeys(held))))
}

func quoteEach(ids []string) string {
	q := make([]string, len(ids))
	for i, id := range ids {
		q[i] = fmt.Sprintf("%q", id)
	}
	return strings.Join(q, ", ")
}

// ModifyPlan can't see attribute-level replacements in resp.RequiresReplace, so this compares directly.
func replacedOtherwise(plan, state instanceGroupModel) bool {
	return !plan.ClusterType.Equal(state.ClusterType) || !plan.ID.Equal(state.ID) ||
		!plan.Region.Equal(state.Region) || !plan.Project.Equal(state.Project) ||
		!plan.SSHAccess.Equal(state.SSHAccess)
}

func (r *instanceGroupResource) platformPools(ctx context.Context, target clusterTarget, id string) (map[string]int64, error) {
	got, err := r.meta.instanceGroupScope().Client.GetInstanceGroup(ctx, target.region, target.project, id, nil)
	if err != nil {
		return nil, err
	}
	sizes := got.Value.DesiredPoolSizes()
	if sizes == nil {
		return nil, errors.New("getInstanceGroup answered 200 OK with no node pools")
	}
	return sizes, nil
}
