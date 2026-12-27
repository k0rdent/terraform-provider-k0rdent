package provider

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/mapvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/setvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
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

const instanceGroupKind = "instance group"

var (
	_ resource.Resource                 = (*instanceGroupResource)(nil)
	_ resource.ResourceWithConfigure    = (*instanceGroupResource)(nil)
	_ resource.ResourceWithImportState  = (*instanceGroupResource)(nil)
	_ resource.ResourceWithIdentity     = (*instanceGroupResource)(nil)
	_ resource.ResourceWithModifyPlan   = (*instanceGroupResource)(nil)
	_ resource.ResourceWithUpgradeState = (*instanceGroupResource)(nil)
	_ resource.ResourceWithMoveState    = (*instanceGroupResource)(nil)
)

func newInstanceGroupResource() resource.Resource {
	r := &instanceGroupResource{}
	r.kind = r.ops
	return r
}

type instanceGroupResource struct {
	meta *Meta
	scopedResource[instanceGroupModel, k0rdent.InstanceGroup]
}

type instanceGroupModel struct {
	ID                  types.String `tfsdk:"id"`
	UID                 types.String `tfsdk:"uid"`
	Region              types.String `tfsdk:"region"`
	Project             types.String `tfsdk:"project"`
	ClusterType         types.String `tfsdk:"cluster_type"`
	ClusterTypeResolved types.String `tfsdk:"cluster_type_resolved"`
	DisplayName         types.String `tfsdk:"display_name"`
	Description         types.String `tfsdk:"description"`
	NodePool            types.Map    `tfsdk:"node_pool"`
	SSHAccess           types.Set    `tfsdk:"ssh_access"`
	SSHPublicKeysWO     types.Map    `tfsdk:"ssh_public_keys_wo"`
	// SSHAccessHeld marks a read that kept ssh_access the platform blanked. See teardown_read.go.
	SSHAccessHeld bool           `tfsdk:"-"`
	State         types.String   `tfsdk:"state"`
	SelfLink      types.String   `tfsdk:"self_link"`
	VPC           types.String   `tfsdk:"vpc"`
	Timeouts      timeouts.Value `tfsdk:"timeouts"`
	AllowReplace  types.Bool     `tfsdk:"allow_replace"`

	uid string
}

func (m instanceGroupModel) metadata() tenantMetadata {
	return tenantMetadata{
		DisplayName: m.DisplayName,
		Description: m.Description,
	}
}

type instanceGroupPoolModel struct {
	Size types.Int64 `tfsdk:"size"`
}

func instanceGroupPoolObjectType() types.ObjectType {
	return types.ObjectType{AttrTypes: map[string]attr.Type{
		"size": types.Int64Type,
	}}
}

func (r *instanceGroupResource) MoveState(context.Context) []resource.StateMover {
	return stateHistories[instanceGroupResourceSuffix].movers()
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

func instanceGroupPoolsRequireReplace(ctx context.Context, req planmodifier.MapRequest, resp *mapplanmodifier.RequiresReplaceIfFuncResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return // the platform's counts are being adopted, not changed
	}

	have := instanceGroupPoolsFrom(ctx, req.StateValue, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}

	want := req.ConfigValue.Elements()
	for id, pool := range want {
		current, known := have[id]
		if !known {
			continue
		}
		if size, ok := poolSize(pool); ok && size < current {
			resp.RequiresReplace = true
			return
		}
	}
}

func poolSize(pool attr.Value) (int64, bool) {
	obj, ok := pool.(types.Object)
	if !ok || obj.IsNull() || obj.IsUnknown() {
		return 0, false
	}
	size, ok := obj.Attributes()["size"].(types.Int64)
	if !ok || size.IsNull() || size.IsUnknown() {
		return 0, false
	}
	return size.ValueInt64(), true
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
	got, err := r.meta.Client.GetInstanceGroupWithResponse(ctx, target.region, target.project, id, nil)
	if err != nil {
		return nil, err
	}
	if got.JSON200 == nil || got.JSON200.NodePools == nil {
		return nil, fmt.Errorf("getInstanceGroup answered %s with no node pools", got.Status())
	}
	out := map[string]int64{}
	for _, p := range *got.JSON200.NodePools {
		out[p.NodePool] = int64(p.DesiredCount)
	}
	return out, nil
}

func (r *instanceGroupResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	defer recordOptIn(ctx, req.Plan, &resp.State, &resp.Diagnostics)
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State)
	var plan instanceGroupModel
	ctx, cancel, target, ok := beginScoped(ctx, req.Plan.Get, timeouts.Value.Create, &resp.Diagnostics, r.meta, instanceGroupStates, &plan)
	if !ok {
		return
	}
	defer cancel()

	pools := instanceGroupPoolsFrom(ctx, plan.NodePool, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	if len(pools) == 0 {
		resp.Diagnostics.AddError(
			"An instance group needs at least one node pool",
			"`node_pool` is empty. The platform creates every pool on the ClusterType, but "+
				"refuses a create that names none. Name at least one, with its size. "+
				"Pool ids come from the bound ClusterType version.",
		)
		return
	}

	// No tags, so no create token: a group found after a lost answer can't be shown to be this one.
	key, ok := checkedCreateKey(plan.ID, false, instanceGroupKind, &resp.Diagnostics)
	if !ok {
		return
	}
	writeOnly, _, diags := configuredWriteOnlyKeys(ctx, req.Config)
	resp.Diagnostics.Append(diags...)
	sshAccess, diags := sshAccessRequest(ctx, plan.SSHAccess, writeOnly)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	body := k0rdent.InstanceGroupCreateRequest{
		Id:          &key.id,
		ClusterType: clusterTypeCreateRef(plan.ClusterType.ValueString()),
		SshAccess:   sshAccess,
	}
	md, diags := plan.metadata().create(ctx)
	resp.Diagnostics.Append(diags...)
	body.DisplayName, body.Description = md.DisplayName, md.Description
	sizes := checkedGroupPoolSizes(pools, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	for _, pool := range sizes {
		entry := zeroElem(body.NodePools)
		entry.NodePool = pool.id
		entry.Size = &pool.size
		body.NodePools = append(body.NodePools, entry)
	}

	create := convergingCreate{
		key: key, kind: instanceGroupKind, what: "create the instance group",
		resourceName: ResourceName(instanceGroupResourceSuffix),
		importID:     scopedImportID(target),
		send: func(ctx context.Context) createAnswer {
			response, err := r.meta.Client.CreateInstanceGroupWithResponse(ctx, target.region, target.project, body)
			return createAnswerFrom(response, err, func(created *k0rdent.InstanceGroup) (string, string) {
				return created.Id, uidOf(created.Uid)
			})
		},
		lookup: func(ctx context.Context, id string) createLookup {
			return lookupCreate(ctx, r.reader(target, id), func(found *k0rdent.InstanceGroup) (string, string) {
				return "", uidOf(found.Uid)
			})
		},
		timeoutID: timeoutMetadataID("instanceGroupId"),
		// An address pool changed during the create, and the contract says to retry it.
		retryOn:   []string{conflictVersion},
		retryWait: r.meta.Wait,
	}
	var last *k0rdent.InstanceGroup
	createFinish[instanceGroupModel]{
		operation: "createInstanceGroup", target: target,
		reportWait: func(diags *diag.Diagnostics, summary string, err error) {
			addAdvisedError(diags, summary, missingSSHAccessAdvice(plan.SSHAccess, last), err)
		},
		wait: func(ctx context.Context, id string) error {
			return instanceGroupStates.awaitSettled(ctx, r.meta.Wait, "the instance group to finish provisioning",
				func(ctx context.Context) (*k0rdent.InstanceGroup, *http.Response, []byte, error) {
					body, resp, raw, err := r.reader(target, id)(ctx)
					last = cmp.Or(body, last)
					return body, resp, raw, err
				})
		},
		read: func(ctx context.Context, id string) (instanceGroupModel, bool, diag.Diagnostics) {
			m, found, diags := r.readAfterCreate(ctx, target, id, plan)
			m.SSHAccess = sshAccessWithoutUnknownCredentials(ctx, m.SSHAccess, &diags)
			return m, found, diags
		},
	}.run(ctx, create, req.Plan, &resp.State, resp.Private, &resp.Diagnostics)
	if !resp.State.Raw.IsNull() {
		resp.Diagnostics.Append(saveFingerprints(ctx, resp.Private, fingerprintsOf(sentKeys(sshAccess)))...)
	}
}

func (r *instanceGroupResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	defer recordOptIn(ctx, req.State, &resp.State, &resp.Diagnostics)
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State, &req.State)
	prior, state, kept := r.ops().refresh(ctx, req, resp)
	if !kept {
		return
	}
	resp.Diagnostics.Append(recordReleased(ctx, resp.Private, state.SSHAccessHeld)...)
	resp.Diagnostics.Append(holdKeysInState(ctx, resp.Private, state.SSHAccess)...)
	resp.Diagnostics.Append(holdPlatformFingerprints(ctx, r.meta, resp.Private, state.SSHAccess, prior.SSHAccess.IsNull())...)
}

func (r *instanceGroupResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State)
	defer recordUpdatedOptIn(ctx, req, resp)
	if onlyOptIn(req) {
		return
	}
	if refuseUncheckedKeys(ctx, req.Private, &resp.Diagnostics) {
		return
	}
	o := r.ops()
	update, ok := beginScopedUpdate(ctx, o, req, resp, "the instance group to finish provisioning")
	if !ok {
		return
	}
	defer update.cancel()
	ctx, plan, state, target := update.ctx, update.plan, update.prior, update.target
	id := state.ID.ValueString()
	leftFailed := false
	if update.changed {
		updated, err := r.meta.Client.UpdateInstanceGroupWithResponse(ctx, target.region, target.project, id,
			k0rdent.InstanceGroupUpdateRequest{
				DisplayName: update.metadata.DisplayName,
				Description: update.metadata.Description,
			})
		if err != nil || (updated.JSON200 == nil && updated.JSON202 == nil) {
			httpResp, respBody := updated.HTTPResult()
			addAPIError(&resp.Diagnostics, "update the instance group", httpResp, respBody, err)
			return
		}
		// The PATCH leaves a failed group failed. One that failed since the plan is still waited on.
		leftFailed = state.State.ValueString() == string(k0rdent.InstanceGroupStateFailed) &&
			updated.JSON200 != nil && updated.JSON200.State != nil &&
			*updated.JSON200.State == k0rdent.InstanceGroupStateFailed
	}

	scaled, diags := r.scaleUp(ctx, target, id, plan, state)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	if scaled || (update.changed && !leftFailed) {
		if err := r.waitForSettled(ctx, target, id, "the instance group to settle"); err != nil {
			addWaitError(&resp.Diagnostics, "The instance group did not settle after the change", err)
			return
		}
	}

	o.readBack(ctx, target, plan, state, "the instance group to settle", "The instance group did not settle after the change", resp)
}

func (r *instanceGroupResource) scaleUp(ctx context.Context, target clusterTarget, id string, plan, state instanceGroupModel) (bool, diag.Diagnostics) {
	want, have, diags := groupPoolCounts(ctx, plan.NodePool, state.NodePool)
	if diags.HasError() {
		return false, diags
	}

	added := addedPoolIDs(want, have)
	if len(added) > 0 {
		held, err := r.platformPools(ctx, target, id)
		if err != nil {
			diags.AddError("Could not read the instance group's pools",
				redactDiagnosticText(fmt.Sprintf("`node_pool` names pools that state doesn't hold, and reading %q to size them "+
					"failed, so nothing was scaled. Run `terraform apply` again. The error: %s", id, err)))
			return false, diags
		}
		for _, poolID := range added {
			current, ok := held[poolID]
			if !ok {
				addNoPoolError(&diags, id, poolID, held)
				return false, diags
			}
			if want[poolID] < current {
				diags.AddAttributeError(path.Root(nameNodePool).AtMapKey(poolID),
					fmt.Sprintf("Pool %q holds more hosts than configured", poolID),
					fmt.Sprintf("The platform says pool %q asks for %d hosts, and `node_pool` names %d. "+
						"There is no in-place shrink, and the plan couldn't read the group to plan a "+
						"replacement, so nothing was changed. Run `terraform plan` again, which plans the "+
						"replacement, or set the size to %d.", poolID, current, want[poolID], current))
				return false, diags
			}
			have[poolID] = current
		}
	}

	grown, _ := retainedPoolChanges(want, have)
	sizes := checkedGroupPoolSizes(grown, &diags)
	if diags.HasError() || len(sizes) == 0 {
		return false, diags
	}
	var body k0rdent.InstanceGroupScaleRequest
	pools := derefOrNil(body.NodePools)
	for _, pool := range sizes {
		entry := zeroElem(pools)
		entry.NodePool = pool.id
		entry.Size = pool.size
		pools = append(pools, entry)
	}
	body.NodePools = &pools
	return true, r.scaleOnce(ctx, target, id, state.UID.ValueString(), body)
}

type instanceGroupPoolSize struct {
	id   string
	size int32
}

func checkedGroupPoolSizes(counts map[string]int64, diags *diag.Diagnostics) []instanceGroupPoolSize {
	sizes := make([]instanceGroupPoolSize, 0, len(counts))
	for _, id := range sortedKeys(counts) {
		size := counts[id]
		if size < 0 || size > math.MaxInt32 {
			diags.AddAttributeError(path.Root(nameNodePool).AtMapKey(id).AtName("size"),
				"Instance group pool size is out of range",
				fmt.Sprintf("Pool %q requests %d hosts. Use a size from 0 to %d.", id, size, math.MaxInt32))
			return nil
		}
		sizes = append(sizes, instanceGroupPoolSize{id: id, size: int32(size)})
	}
	return sizes
}

// A lifecycle 409 is waited out. A 503 is tolerated only for the provisional window, since some never clear.
func (r *instanceGroupResource) scaleOnce(ctx context.Context, target clusterTarget, id, uid string, body k0rdent.InstanceGroupScaleRequest) diag.Diagnostics {
	var diags diag.Diagnostics

	var scaled *k0rdent.ScaleInstanceGroupResponse
	blocked, attempt := "", 0
	err := awaitAdmitted(ctx, r.meta.Wait, "the instance group to admit the scale",
		func(ctx context.Context) (*http.Response, []byte, error) {
			attempt++
			if err := r.confirmScaleResend(ctx, target, id, uid, attempt); err != nil {
				return nil, nil, sendRefused{err}
			}
			var err error
			scaled, err = r.meta.Client.ScaleInstanceGroupWithResponse(ctx, target.region, target.project, id, body)
			return rawWriteResult(scaled, err)
		},
		func(ctx context.Context, resp *http.Response, raw []byte) (bool, *k0rdent.APIError, error) {
			if scaled.JSON200 != nil {
				return true, nil, nil
			}
			var refusal *k0rdent.APIError
			if !errors.As(k0rdent.CheckResponse(resp, raw), &refusal) {
				return false, nil, answeredWithout(resp, instanceGroupKind)
			}
			switch {
			case refusal.StatusCode == http.StatusUnprocessableEntity && r.confirmedGroupScale(ctx, target, id, uid, body):
				return true, nil, nil
			case refusal.StatusCode == http.StatusServiceUnavailable:
				logScaleRetry(ctx, id, attempt, refusal)
				return false, refusal, provisionalFailure{err: refusal}
			case isLifecycleConflict(refusal):
				var err error
				blocked, err = r.checkGroupScaleConflict(ctx, target, id, refusal)
				if err != nil {
					return false, nil, err
				}
			default:
				return false, nil, refusal
			}
			logScaleRetry(ctx, id, attempt, refusal)
			return false, refusal, nil
		})
	if err == nil {
		return diags
	}
	addAdvisedError(&diags, "Could not scale the instance group", scaleAdvice(err, blocked), err)
	return diags
}

func (r *instanceGroupResource) confirmScaleResend(ctx context.Context, target clusterTarget, id, uid string, attempt int) error {
	if attempt == 1 || uid == "" {
		return nil
	}
	group, resp, raw, err := r.reader(target, id)(ctx)
	switch {
	case err != nil && ctx.Err() == nil && gatewayOrDrop(nil, err):
		return provisionalFailure{err: err}
	case err != nil:
		return err
	case group != nil:
	case isNotFound(resp, raw):
		return fmt.Errorf("the instance group %q disappeared before the scale resend", id)
	case resp != nil && (resp.StatusCode == http.StatusServiceUnavailable || gatewayOrDrop(resp, nil)):
		return provisionalFailure{err: k0rdent.CheckResponse(resp, raw)}
	default:
		if refused := k0rdent.CheckResponse(resp, raw); refused != nil {
			return refused
		}
		return answeredWithout(resp, instanceGroupKind)
	}
	if moved := (deleteIdentity{id: id, uid: uid}).check(instanceGroupKind, uidOf(group.Uid)); moved != nil {
		return fmt.Errorf("the instance group changed identity before the scale resend: %w", moved)
	}
	return nil
}

func (r *instanceGroupResource) checkGroupScaleConflict(ctx context.Context, target clusterTarget, id string, refusal *k0rdent.APIError) (string, error) {
	group, resp, raw, err := r.reader(target, id)(ctx)
	switch {
	case err != nil && ctx.Err() == nil && gatewayOrDrop(nil, err):
		return "", provisionalFailure{err: err}
	case err != nil:
		return "", err
	case group != nil:
	case isNotFound(resp, raw):
		return "", refusal
	case resp != nil && (resp.StatusCode == http.StatusServiceUnavailable || gatewayOrDrop(resp, nil)):
		return "", provisionalFailure{err: k0rdent.CheckResponse(resp, raw)}
	default:
		if refused := k0rdent.CheckResponse(resp, raw); refused != nil {
			return "", refused
		}
		return "", answeredWithout(resp, instanceGroupKind)
	}
	state, reported := instanceGroupStates.stateOf(group)
	if !reported {
		return "", refusal
	}
	switch k0rdent.InstanceGroupState(state) {
	case k0rdent.InstanceGroupStateActive, k0rdent.InstanceGroupStateCreating, k0rdent.InstanceGroupStateUpdating:
		return "", nil
	case k0rdent.InstanceGroupStateFailed, k0rdent.InstanceGroupStateDeleting, k0rdent.InstanceGroupStateDeleted:
		return state, refusal
	default:
		return "", unknownStateError(instanceGroupKind, state)
	}
}

func (r *instanceGroupResource) confirmedGroupScale(ctx context.Context, target clusterTarget, id, uid string, body k0rdent.InstanceGroupScaleRequest) bool {
	requested := derefOrNil(body.NodePools)
	if len(requested) == 0 {
		return false
	}
	group, _, _, err := r.reader(target, id)(ctx)
	if err != nil || group == nil || group.State == nil || group.NodePools == nil {
		return false
	}
	switch *group.State {
	case k0rdent.InstanceGroupStateActive, k0rdent.InstanceGroupStateUpdating:
	default:
		return false
	}
	if uid != "" && uidOf(group.Uid) != uid {
		return false
	}
	pools := make(map[string]k0rdent.NodePool, len(*group.NodePools))
	for _, pool := range *group.NodePools {
		pools[pool.NodePool] = pool
	}
	for _, want := range requested {
		pool, ok := pools[want.NodePool]
		if !ok || pool.DesiredCount != want.Size || pool.ReadyCount == nil || pool.NotReadyCount == nil ||
			int64(*pool.ReadyCount)+int64(*pool.NotReadyCount) != int64(want.Size) {
			return false
		}
	}
	return true
}

func logScaleRetry(ctx context.Context, id string, attempt int, refusal *k0rdent.APIError) {
	tflog.Info(ctx, "the platform has not admitted the instance group scale yet, retrying", map[string]any{
		nameInstanceGroup: id,
		nameAttempt:       attempt,
		nameStatus:        refusal.StatusCode,
		"request_id":      refusal.RequestID,
	})
}

func isLifecycleConflict(e *k0rdent.APIError) bool {
	return e.StatusCode == http.StatusConflict && onlyReasons(e, conflictInUse, conflictState)
}

func scaleAdvice(err error, blocked string) string {
	var e *k0rdent.APIError
	errors.As(err, &e)
	switch {
	case isWriteInFlight(err):
		return "The timeout ran out while a scale request was on its way, so the platform may have " +
			"admitted it. Run `terraform apply -refresh-only` before applying again."
	case e == nil:
		return ""
	case e.StatusCode == http.StatusServiceUnavailable:
		return "The platform kept answering 503 to the scale, and its message above says why. Some of " +
			"these clear on their own and some need an operator. Nothing was scaled. Apply again later, " +
			"and quote the request id if it persists."
	case isRefusedUntilTimeout(err):
		return "The platform was still refusing the scale when the `update` timeout ran out: another " +
			"operation on the group was in flight, or its quota accounting had not settled. Nothing was " +
			"scaled. Apply again, or raise the timeout."
	case blocked != "":
		return fmt.Sprintf("The instance group is %s, and the platform scales only an active group, "+
			"so waiting would not help.", blocked)
	case e.HasReason("QUOTA_EXCEEDED"):
		return quotaAdvice(quotaRefusals(e))
	case e.HasReason("POOL_COUNT_MISMATCH"):
		return "A pool's desired size disagrees with the hosts it holds, usually after a scale that " +
			"failed, and the platform will not scale it until that is corrected. The message above names " +
			"the number it holds. The correction is a scale naming exactly that number, which provisions " +
			"nothing. This provider does not send it, because a size below the one in state plans a " +
			"replacement. Send it outside Terraform, run `terraform apply -refresh-only`, then apply again."
	case e.HasReason("POOL_EMPTY"):
		return "The pool holds no hosts, and the platform cannot grow an empty pool yet: a scale extends " +
			"the pool's existing reservation, and an empty pool has none. Replacing the group with " +
			"`terraform apply -replace` provisions it at the configured size, along with every other pool."
	case e.HasReason("POOL_HOSTS_NOT_PROVISIONED"):
		return "A host in the pool has not finished provisioning, and the platform scales a pool only " +
			"once every host it holds has. Apply again when it finishes. A host that cannot recover has to " +
			"be removed from the pool's reservation first."
	case e.HasReason("RESERVATION_RELEASED"):
		return "The pool's reservation was released, so it holds no hosts and can never grow. The " +
			"platform's answer is a new instance group: replace this one with `terraform apply -replace`."
	case e.HasReason("RESERVATION_DRIFTED"):
		return "The compute and infrastructure services disagree about this pool's reservation, and " +
			"nothing was changed. This clears once they agree again. If it does not, an administrator has " +
			"to reconcile them, and the request id is what to quote."
	}
	return ""
}

func quotaAdvice(refusals []quotaRefusal) string {
	const unchanged = " Applying again unchanged gets the same answer."
	if len(refusals) == 0 {
		return "The scale does not fit the quota. Grow the pools by less, free capacity, or have the limit raised." +
			unchanged
	}
	tightest := refusals[0]
	for _, q := range refusals[1:] {
		if q.Admissible < tightest.Admissible {
			tightest = q
		}
	}
	room := "free capacity in the organization or the project, or have the binding limit raised."
	if tightest.BindingScope != "" {
		room = "free capacity under the " + tightest.BindingScope + " limit, or have it raised."
	}
	const increases = "Requested and admissible are increases summed across the pools this apply grows, " +
		"not target sizes. "
	if tightest.Admissible <= 0 {
		return increases + "No increase fits: " + room + unchanged
	}
	hosts := "hosts"
	if tightest.Admissible == 1 {
		hosts = "host"
	}
	return increases + fmt.Sprintf("Grow them by at most %d %s in total, or %s", tightest.Admissible, hosts, room) +
		unchanged
}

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
	got, err := r.meta.Client.GetInstanceGroupWithResponse(ctx, target.region, target.project, state.ID.ValueString(), nil)
	if err != nil || got.JSON200 == nil || got.JSON200.NodePools == nil {
		answer, raw := got.HTTPResult()
		tflog.Debug(ctx, "could not read the instance group's pools before planning a scale",
			withRequestID(map[string]any{nameInstanceGroup: state.ID.ValueString()}, answer, raw))
		return
	}
	// In flight, desiredCount is already the new target while hosts arrive.
	if got.JSON200.State == nil || *got.JSON200.State != k0rdent.InstanceGroupStateActive {
		return
	}
	warnDivergedGroupPools(got.JSON200, grown, &resp.Diagnostics)
}

func warnDivergedGroupPools(group *k0rdent.InstanceGroup, grown map[string]int64, diags *diag.Diagnostics) {
	for _, p := range *group.NodePools {
		if _, growing := grown[p.NodePool]; !growing || p.ReadyCount == nil || p.NotReadyCount == nil {
			continue
		}
		held := *p.ReadyCount + *p.NotReadyCount
		if held == p.DesiredCount {
			continue
		}
		diags.AddAttributeWarning(path.Root(nameNodePool).AtMapKey(p.NodePool),
			fmt.Sprintf("Pool %q cannot be scaled until its desired size is corrected", p.NodePool),
			fmt.Sprintf("The platform says this pool asks for %d hosts and holds %d, usually after a scale "+
				"that could not find hosts. It refuses to scale a pool in that state (POOL_COUNT_MISMATCH), "+
				"so this apply will fail at the scale.\n\nThe correction is a scale naming %d, which records "+
				"what the pool holds and provisions nothing. This provider does not send it, because a size "+
				"below the one in state plans a replacement. Send it outside Terraform, run "+
				"`terraform apply -refresh-only`, then plan again.", p.DesiredCount, held, held))
	}
}

func (r *instanceGroupResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	r.ops().Delete(ctx, req, resp, func(t clusterTarget, at instanceGroupModel) func(context.Context) (*http.Response, []byte, error) {
		return func(ctx context.Context) (*http.Response, []byte, error) {
			return rawWriteResult(r.meta.Client.DeleteInstanceGroupWithResponse(ctx, t.region, t.project, at.ID.ValueString()))
		}
	})
}

func (r *instanceGroupResource) ops() scopedOps[instanceGroupModel, k0rdent.InstanceGroup] {
	return scopedOps[instanceGroupModel, k0rdent.InstanceGroup]{
		meta: r.meta, states: instanceGroupStates,
		reader: func(t clusterTarget, at instanceGroupModel) stateRead[k0rdent.InstanceGroup] {
			return r.reader(t, at.ID.ValueString())
		},
		read: func(ctx context.Context, t clusterTarget, at, prior instanceGroupModel) (instanceGroupModel, bool, diag.Diagnostics) {
			return r.read(ctx, t, at.ID.ValueString(), prior)
		},
		resumeRead: func(ctx context.Context, t clusterTarget, at, prior instanceGroupModel) (instanceGroupModel, bool, diag.Diagnostics) {
			return r.readAfterCreate(ctx, t, at.ID.ValueString(), prior)
		},
	}
}

func (m instanceGroupModel) scoped() scopedFields {
	return scopedFields{m.Region, m.Project, m.ID.ValueString(), cmp.Or(m.uid, m.UID.ValueString()), m.State, m.Timeouts}
}

func (r *instanceGroupResource) read(ctx context.Context, target clusterTarget, id string, prior instanceGroupModel) (instanceGroupModel, bool, diag.Diagnostics) {
	return r.readVPC(ctx, target, id, prior, false)
}

func (r *instanceGroupResource) readAfterCreate(ctx context.Context, target clusterTarget, id string, prior instanceGroupModel) (instanceGroupModel, bool, diag.Diagnostics) {
	return r.readVPC(ctx, target, id, prior, true)
}

func (r *instanceGroupResource) readVPC(ctx context.Context, target clusterTarget, id string, prior instanceGroupModel, waitVPC bool) (instanceGroupModel, bool, diag.Diagnostics) {
	got, diags := readObject(ctx, instanceGroupKind, r.reader(target, id))
	if got == nil {
		return instanceGroupModel{}, false, diags
	}
	out, d := instanceGroupStateFrom(ctx, *got, prior)
	diags.Append(d...)
	out.VPC = types.StringNull()
	if got.Uid != nil {
		uid := got.Uid.String()
		params := k0rdent.ListVPCsParams{InstanceGroupId: &uid}
		if waitVPC && stateString(got.State) == string(k0rdent.InstanceGroupStateActive) {
			out.VPC, d = r.vpcAfterCreate(ctx, target, *got, params)
		} else {
			out.VPC, d = ownedVPC(ctx, r.meta, target, params)
		}
		diags.Append(d...)
	}
	if !diags.HasError() {
		out.VPC = holdVPCThroughTeardown(r.meta, target, releasedInputs(instanceGroupStates, *got), out.VPC, prior.VPC)
	}
	if !diags.HasError() && prior.ClusterType.IsNull() {
		out.ClusterType = importedClusterTypeRef(ctx, r.meta, target.region, out.ClusterType)
	}
	out.uid = uidOf(got.Uid)
	return out, true, diags
}

func (r *instanceGroupResource) vpcAfterCreate(ctx context.Context, target clusterTarget, group k0rdent.InstanceGroup, params k0rdent.ListVPCsParams) (types.String, diag.Diagnostics) {
	out, diags := ownedVPC(ctx, r.meta, target, params)
	if diags.HasError() || !out.IsNull() || r.meta.Wait.OwnedVPCWindow <= 0 {
		return out, diags
	}

	expected, d := r.typeDeclaresVPCs(ctx, target.region, group)
	diags.Append(d...)
	if !expected {
		return out, diags
	}
	out, d = ownedVPCAfterCreate(ctx, r.meta, target, instanceGroupKind, group.Id, params)
	diags.Append(d...)
	return out, diags
}

func (r *instanceGroupResource) typeDeclaresVPCs(ctx context.Context, region string, group k0rdent.InstanceGroup) (bool, diag.Diagnostics) {
	var diags diag.Diagnostics
	warn := func(failed diag.Diagnostics) (bool, diag.Diagnostics) {
		detail := fmt.Sprintf("The instance group %q settled, but its bound ClusterType version couldn't be read, "+
			"so whether it owns a VPC couldn't be confirmed. The instance group is ready to use, and state keeps it "+
			"with `vpc` null after one lookup. Run apply again: it reads the VPC's id and creates anything that uses `vpc`.", group.Id)
		for _, e := range failed.Errors() {
			detail += "\n\n" + e.Summary() + "\n\n" + e.Detail()
		}
		diags.AddWarning("The instance group's VPC couldn't be confirmed", detail)
		return false, diags
	}

	typeID, versionID := refTypeAndVersion(group.ClusterType)
	id, err := uuid.Parse(versionID)
	if typeID == "" || err != nil {
		return warn(diags)
	}
	got, err := r.meta.Client.GetClusterTypeVersionWithResponse(ctx, region, typeID, id)
	if err != nil || got.JSON200 == nil {
		var failed diag.Diagnostics
		httpResp, body := got.HTTPResult()
		addAPIError(&failed, "read the instance group's version of the cluster type", httpResp, body, err)
		return warn(failed)
	}
	return len(got.JSON200.NetworkSchema.Vpcs) > 0, diags
}

func instanceGroupStateFrom(ctx context.Context, g k0rdent.InstanceGroup, prior instanceGroupModel) (instanceGroupModel, diag.Diagnostics) {
	var diags diag.Diagnostics

	md := prior.metadata().read(metadataAnswer{DisplayName: g.DisplayName, Description: g.Description})
	out := instanceGroupModel{

		ID:                  types.StringValue(g.Id),
		Region:              prior.Region,
		Timeouts:            prior.Timeouts,
		Project:             prior.Project,
		DisplayName:         md.DisplayName,
		Description:         md.Description,
		SelfLink:            stringOrNull(g.SelfLink),
		UID:                 uidValue(g.Uid),
		ClusterTypeResolved: types.StringValue(g.ClusterType),
		State:               types.StringNull(),
		SSHPublicKeysWO:     types.MapNull(types.ListType{ElemType: types.StringType}),
	}
	if g.State != nil {
		out.State = types.StringValue(string(*g.State))
	}
	sshAccess, d := sshAccessState(ctx, g.SshAccess, prior.SSHAccess)
	diags.Append(d...)
	out.SSHAccess, out.SSHAccessHeld = heldThroughTeardown(releasedInputs(instanceGroupStates, g),
		g.SshAccess == nil || len(*g.SshAccess) == 0, sshAccess, prior.SSHAccess)
	if out.SSHAccessHeld && g.State != nil && *g.State == k0rdent.InstanceGroupStateFailed {
		diags.AddWarning(
			"The platform reports no SSH users on this failed instance group",
			fmt.Sprintf("%q is `failed` and the platform answers no SSH users for it, which is what a "+
				"delete whose teardown failed leaves. State keeps the configured `ssh_access` so a "+
				"destroy can run again. If the group is meant to stay, only the platform's record of "+
				"those users is gone: SSH access is set when a host is provisioned and isn't removed "+
				"from a running one, so its hosts may still take their keys. To revoke them, destroy "+
				"the group or replace it with `terraform apply -replace`. Removing `ssh_access` from "+
				"the configuration only records that state has none, and changes nothing on the hosts.", g.Id),
		)
	}

	configured := prior.ClusterType.ValueString()
	switch {
	case configured == "":
		out.ClusterType = types.StringValue(g.ClusterType)
	case clusterTypeRefEquivalent(configured, g.ClusterType) != refMismatch:
		out.ClusterType = prior.ClusterType
	default:
		out.ClusterType = types.StringValue(g.ClusterType)
	}

	if g.NodePools == nil && !prior.NodePool.IsNull() && !prior.NodePool.IsUnknown() {
		out.NodePool = prior.NodePool
		diags.AddWarning(
			"The platform did not report the node pools",
			fmt.Sprintf("`getInstanceGroup` returned %q with no `nodePools`. The known pools "+
				"are kept in state.", g.Id),
		)
		return out, diags
	}
	// The platform creates every pool on the ClusterType, so only the pools state holds are kept. An import takes all.
	known := prior.NodePool.Elements()
	narrow := !prior.NodePool.IsNull() && !prior.NodePool.IsUnknown()
	pools := map[string]instanceGroupPoolModel{}
	if g.NodePools != nil {
		for _, p := range *g.NodePools {
			if _, ok := known[p.NodePool]; ok || !narrow {
				pools[p.NodePool] = instanceGroupPoolModel{Size: types.Int64Value(int64(p.DesiredCount))}
			}
		}
	}

	m, d := types.MapValueFrom(ctx, instanceGroupPoolObjectType(), pools)
	diags.Append(d...)
	out.NodePool = m

	return out, diags
}

func (r *instanceGroupResource) waitForSettled(ctx context.Context, target clusterTarget, id, what string) error {
	return instanceGroupStates.awaitSettled(ctx, r.meta.Wait, what, r.reader(target, id))
}

func (r *instanceGroupResource) reader(target clusterTarget, id string) stateRead[k0rdent.InstanceGroup] {
	return func(ctx context.Context) (*k0rdent.InstanceGroup, *http.Response, []byte, error) {
		return readJSON200(r.meta.Client.GetInstanceGroupWithResponse(ctx, target.region, target.project, id, nil))
	}
}

var instanceGroupStates = stateKind[k0rdent.InstanceGroup]{
	name:     instanceGroupKind,
	resource: instanceGroupResourceSuffix,
	uid:      func(g k0rdent.InstanceGroup) string { return uidOf(g.Uid) },
	long:     true,
	deleting: string(k0rdent.InstanceGroupStateDeleting),
	// A delete of a creating group cancels the create, so only an updating one is waited out.
	busy: []string{string(k0rdent.InstanceGroupStateUpdating)},
	released: []string{string(k0rdent.InstanceGroupStateDeleting), string(k0rdent.InstanceGroupStateFailed),
		string(k0rdent.InstanceGroupStateDeleted)},
	state: func(g k0rdent.InstanceGroup) (string, bool) {
		if g.State == nil {
			return "", false
		}
		return string(*g.State), true
	},
	detail: func(g k0rdent.InstanceGroup) string {
		return stateDetail(g.StateMessage, reasonString(g.StateReason))
	},
	reason: func(g k0rdent.InstanceGroup) string { return reasonString(g.StateReason) },
	settle: stateTable{
		missing: stateRule{verdict: settled},
		states: map[string]stateRule{
			// active can carry the reason an earlier scale failed, which doesn't fail the wait.
			string(k0rdent.InstanceGroupStateActive):   {verdict: settled},
			string(k0rdent.InstanceGroupStateCreating): {verdict: keepWaiting},
			string(k0rdent.InstanceGroupStateUpdating): {verdict: keepWaiting},
			string(k0rdent.InstanceGroupStateDeleting): {verdict: keepWaiting},
			string(k0rdent.InstanceGroupStateFailed):   {verdict: failsTerminally, detail: true},
			string(k0rdent.InstanceGroupStateDeleted):  {verdict: failsTerminally},
		},
	},
	delete: stateTable{
		missing: stateRule{verdict: keepWaiting},
		states: map[string]stateRule{
			string(k0rdent.InstanceGroupStateDeleted):  {verdict: settled},
			string(k0rdent.InstanceGroupStateDeleting): {verdict: keepWaiting},
			// A delete that cancels a create reads creating, then briefly failed, then 404.
			string(k0rdent.InstanceGroupStateCreating): {verdict: keepWaiting},
			// A failed teardown stays failed, so failed is tolerated only for the provisional window.
			string(k0rdent.InstanceGroupStateFailed):   {verdict: failsProvisionally, detail: true},
			string(k0rdent.InstanceGroupStateActive):   {verdict: failsTerminally, says: afterDelete},
			string(k0rdent.InstanceGroupStateUpdating): {verdict: failsTerminally, says: afterDelete},
		},
	},
}

func instanceGroupPoolsFrom(ctx context.Context, m types.Map, diags *diag.Diagnostics) map[string]int64 {
	out := map[string]int64{}
	if m.IsNull() || m.IsUnknown() {
		return out
	}
	var pools map[string]instanceGroupPoolModel
	diags.Append(m.ElementsAs(ctx, &pools, false)...)
	for id, p := range pools {
		if p.Size.IsNull() || p.Size.IsUnknown() {
			continue
		}
		out[id] = p.Size.ValueInt64()
	}
	return out
}

func (r *instanceGroupResource) refuseExisting(ctx context.Context, plan tfsdk.Plan, _ tfsdk.Config, diags *diag.Diagnostics) {
	found, ok := readPlanned(ctx, r.meta, plan, instanceGroupKind, instanceGroupResourceSuffix, func(target clusterTarget, id string) (string, bool, error) {
		got, err := r.meta.Client.GetInstanceGroupWithResponse(ctx, target.region, target.project, id, nil)
		if err != nil || got.JSON200 == nil {
			return "", false, err
		}
		return stateString(got.JSON200.State), true, nil
	})
	if ok {
		found.warnReplacing(diags)
	}
}
