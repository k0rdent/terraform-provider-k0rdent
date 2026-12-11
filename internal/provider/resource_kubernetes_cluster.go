package provider

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/listvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/setvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/listplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/mapplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/setplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

var (
	_ resource.Resource                   = (*clusterResource)(nil)
	_ resource.ResourceWithConfigure      = (*clusterResource)(nil)
	_ resource.ResourceWithImportState    = (*clusterResource)(nil)
	_ resource.ResourceWithIdentity       = (*clusterResource)(nil)
	_ resource.ResourceWithModifyPlan     = (*clusterResource)(nil)
	_ resource.ResourceWithUpgradeState   = (*clusterResource)(nil)
	_ resource.ResourceWithMoveState      = (*clusterResource)(nil)
	_ resource.ResourceWithValidateConfig = (*clusterResource)(nil)
)

func newClusterResource() resource.Resource {
	r := &clusterResource{}
	r.kind = func() scopedOps[clusterModel, k0rdent.Cluster] {
		return scopedOps[clusterModel, k0rdent.Cluster]{meta: r.meta, states: clusterStates}
	}
	return r
}

func (r *clusterResource) MoveState(context.Context) []resource.StateMover {
	return stateHistories[clusterResourceSuffix].movers()
}

func (r *clusterResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Version: stateHistories[clusterResourceSuffix].version(),
		MarkdownDescription: "A Kubernetes cluster, created from a ClusterType in a project.\n\nRequires `region` and " +
			"`project`, on the provider block or on this resource. Create, scale and destroy run " +
			"asynchronously. The resource waits for each to settle, up to its " +
			"`timeouts` block. Create and delete default to `" +
			shortDuration(DefaultLongOperationTimeout) +
			"`, the rest to the provider's `operation_timeout`.\n\nA wait that times out, or a run that is " +
			"interrupted, does not stop the operation, which keeps running on the platform. By default a " +
			"create that stops waiting fails, and Terraform taints the cluster. `on_create_timeout = " +
			"\"keep\"` instead records a timed-out create untainted with the last lifecycle state it read, " +
			"usually `creating`. A postcondition on that state can fail the run, and the next apply waits " +
			"for the same cluster. With `keep` or a `create_token`, an interrupted create is recorded the " +
			"same way. Otherwise, run `terraform untaint` on it and then `terraform apply`, which waits for " +
			"the same cluster. A replacement plan warns before approval. The warning explains whether apply " +
			"will cancel an operation still in progress or delete the cluster before creating it again. A " +
			"failed cluster's delete can fail too. If another cluster holds `id` without the provider's create " +
			"token, the plan refuses the create unless `allow_replace = true`. This includes clusters created " +
			"outside Terraform. A cluster with the token can pass the plan. Apply " +
			"checks for ownership. If another state holds the cluster, the create fails with \"already " +
			"exists\" and deletes nothing. A destroy that stops waiting leaves the cluster in state, and the " +
			"next `terraform destroy` waits for the same delete without sending another. `terraform " +
			"destroy` runs the same plan first and may refuse a tainted cluster without a token. Imported " +
			"clusters can hit this case. Run `terraform untaint` on the cluster, then run `terraform " +
			"destroy`. If the state doesn't hold it, `terraform destroy -refresh=false` skips that plan. A " +
			"run killed before the create returns, such as by `kill -9` or a lost CI runner, saves no " +
			"managed object. The cluster keeps being built with nothing in state: `terraform destroy` finds " +
			"nothing to destroy. With the same durable `create_token` on the next apply, it adopts that " +
			"cluster and records its UID. A supplied durable token that doesn't match is refused without " +
			"import advice. If no durable token is configured and the name is taken, the provider can give " +
			"a `terraform import` command.\n\nA failed create retained with [`on_create_timeout = " +
			"\"keep\"`](#on_create_timeout) is an exception to the provider's replacement guard. It can plan " +
			"replacement without `allow_replace` while its recorded UID and failed create operation still " +
			"match the platform. Terraform's own `-replace` and taint-driven replacement are outside that " +
			"guard.\n\nThe platform deletes a cluster once its operation stops. If the cluster is `creating` " +
			"or `updating`, destroy first cancels the operation and reports the cancellation. Both steps " +
			"share the delete timeout. If the last refresh saw an operation, a plan that destroys the cluster " +
			"warns before approval. So does a plan that replaces an untainted cluster. Cancellation stops " +
			"the operation. A cancelled upgrade leaves the cluster `failed`. A plan that replaces a tainted cluster warns from the " +
			"platform's read, since Terraform doesn't show the provider the tainted one. Destroy is the " +
			"only operation that cancels work. This includes the destroy in a replacement. Set " +
			"`on_destroy_busy = \"wait\"` to wait for the work to finish. To cancel it and keep the cluster, " +
			"invoke the `" +
			ResourceName(clusterCancelOperationActionSuffix) +
			"` action.",
		Blocks: map[string]schema.Block{
			nameTimeouts: hardwareTimeouts(ctx),
		},
		Attributes: map[string]schema.Attribute{
			nameRegion:  regionAttribute(),
			nameProject: projectAttribute(),
			"id":        hardwareIDAttribute("Cluster"),
			"uid":       uidAttribute(nameCluster),
			nameClusterType: schema.StringAttribute{
				Required: true,
				MarkdownDescription: "Reference to the ClusterType to create this cluster from, as returned in a cluster type's " +
					"`self_link`, for example `" +
					exampleClusterTypeRef +
					"`. The `/versions/{id}` segment is optional: omit it to bind the ClusterType's current " +
					"version, include it to pin one. Both a path and an absolute URL are accepted. Changing it to " +
					"another ClusterType replaces the cluster.\n\nPin a later `available` version of the same " +
					"ClusterType to upgrade in place. The plan counts the version steps. Apply waits after each " +
					"step and skips any `draft` or `deprecated` versions in between. The update timeout bounds the " +
					"whole apply. If a step fails, the apply stops, state records the version the cluster reached, " +
					"and nothing is deleted. The platform won't retry an upgrade from `failed`. While the cluster " +
					"reports `failed`, the provider refuses a different ClusterType version regardless of " +
					"`on_failed` or `allow_replace`. That includes the configuration after a failed step, until you " +
					"set `cluster_type` back to the version in `cluster_type_resolved`, the one the refusal names. " +
					"Set `on_failed = \"keep\"` too, or the next apply waits for the `failed` cluster, as `on_failed` " +
					"says, and fails if it stays `failed`. Pin the later version again once the platform reports " +
					"the cluster `active`.\n\nApply schedules node count changes before or after each upgrade step, " +
					"where the pool bounds allow them. The API checks scaling against the current version and " +
					"checks upgrades against the target version. The plan warns if no order works. It also warns " +
					"for earlier, non-`available` or missing target versions, and if a BMaaS-only version blocks " +
					"the upgrade. A refused version change warns \"" + versionRefusal +
					"\" at plan time. Apply fails with the same message before changing the cluster. `terraform destroy` " +
					"still works. See `cluster_type_resolved` for what the platform bound." +
					knownGap("Tenants can't inspect the hardware or image behind a ClusterType's machine types. "+
						"To choose particular hardware, use a ClusterType named by an operator."),
				PlanModifiers: []planmodifier.String{clusterTypeVersionGuard()},
				Validators:    []validator.String{clusterTypeRefForm, clusterTypeVersionRef},
			},
			"cluster_type_resolved": schema.StringAttribute{
				Computed: true,
				MarkdownDescription: "The `clusterType` value the platform returned, verbatim. The platform's value can differ from " +
					"`cluster_type`. It can resolve an unversioned reference to a pinned `/versions/{id}` reference " +
					"or return a path for an absolute URL. This attribute exists so that resolution is visible in " +
					"state rather than hidden by the provider's comparison.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			nameKubernetesVersion: schema.StringAttribute{
				Computed: true,
				MarkdownDescription: "The Kubernetes version the bound ClusterType version carries, such as `v1.35.1+k0s.0`, read " +
					"from that version's `k8s.k0sVersion`. The Kubernetes version is read only. The platform " +
					"chooses it from the ClusterType version. Change it by pinning `cluster_type` to a later " +
					"version. A plan that upgrades shows the version the upgrade reaches. This is the bound " +
					"version. During an upgrade, the `" +
					ResourceName(clusterDataSourceSuffix) +
					"` data source's `control_plane_version` reports what the control plane currently runs. Null " +
					"when the bound version carries no Kubernetes configuration, or the platform no longer finds it.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			nameDisplayName: schema.StringAttribute{
				Optional:            true,
				Computed:            true,
				MarkdownDescription: "Human-friendly name. Mutable.",
			},
			nameDescription: schema.StringAttribute{
				Optional:            true,
				Computed:            true,
				MarkdownDescription: "Free-form description. Mutable.",
			},
			"tags": schema.MapAttribute{
				Optional:    true,
				Computed:    true,
				ElementType: types.StringType,
				MarkdownDescription: "User-defined labels. Terraform owns the whole map, and the next apply " +
					"removes a tag set another way. An apply with `adopt_only = true` keeps the platform's tags. Mutable.",
				Validators: []validator.Map{reservedTags},
			},
			tagsAllAttribute: tagsAllSchemaAttribute(""),
			nameNodePool: schema.MapNestedAttribute{
				Optional:      true,
				Computed:      true,
				PlanModifiers: []planmodifier.Map{mapplanmodifier.UseStateForUnknown()},
				MarkdownDescription: "Per-pool node counts, keyed by the ClusterType node pool's id.\n\nThis is a **sparse override " +
					"set**, not the full pool list. The platform creates every pool on the bound ClusterType " +
					"version. Pools absent from this map use their default counts. A pool named here is managed by " +
					"Terraform: changing its count scales the cluster. A pool left out is left to the ClusterType's " +
					"default and is not drift-checked.\n\nOmit the attribute entirely and the platform's counts are " +
					"read into state as-is." +
					knownGap("The platform exposes the machine type by name only. "+
						"To choose a pool for its hardware, write the pool ID as a literal."),
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						nameNodeCount: schema.Int64Attribute{
							Required: true,
							MarkdownDescription: "Number of nodes in this pool. Must lie within the ClusterType " +
								"pool's `node_count_min` and `node_count_max` where those are set.",
							Validators: []validator.Int64{int64validator.AtLeast(0)},
						},
					},
				},
				Validators: []validator.Map{poolKeys()},
			},
			nameNodeCount: schema.Int64Attribute{
				Computed:            true,
				MarkdownDescription: "Total nodes across every pool the cluster has, as reported by the platform.",
				PlanModifiers:       []planmodifier.Int64{int64planmodifier.UseStateForUnknown()},
			},
			nameState: schema.StringAttribute{
				Computed: true,
				MarkdownDescription: "Lifecycle state as last read. This resource waits for a settled state, so it is normally " +
					"`active`. If the platform reports `failed`, the plan warns with the platform's reason. It " +
					"plans an update that waits for recovery unless `on_failed` is `keep`. A failed create retained " +
					"with [`on_create_timeout = \"keep\"`](#on_create_timeout) is an exception to the provider's " +
					"replacement guard. It can plan replacement without `allow_replace` while its recorded UID and " +
					"failed create operation still match the platform.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			nameSelfLink: schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "Platform-defined reference to this cluster.",
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			nameAPIEndpoint: schema.StringAttribute{
				Computed: true,
				MarkdownDescription: apiEndpointDescription() +
					" Refresh reads the URL from the platform. A URL that arrives after create or changes later " +
					"updates state without planning a cluster change.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseNonNullStateForUnknown()},
			},
			"vpc": schema.StringAttribute{
				Computed: true,
				MarkdownDescription: "Id of the VPC this cluster brought with it. Name the VPC through this attribute. " +
					"When a create with `adopt_only = false` reaches `active`, the provider waits up to 2 minutes, within the create timeout, for the platform to list " +
					"the VPC. If it still isn't listed, the apply keeps the cluster with this attribute null and warns, and " +
					"the next apply reads it. " +
					"A data source can leave the ID unknown at plan time. This attribute stays known during an update, " +
					"so dependent peerings and security group bindings avoid replacement. A peering takes it as " +
					"`vpc`, and a peering in this project that points at it takes it " +
					"as `remote_vpc`.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			nameSecurityGroups:    clusterSecurityGroupsAttribute(),
			nameStorageCeilingGiB: storageCeilingAttribute(),
			nameSSHAccess: schema.SetNestedAttribute{
				Optional: true,
				Computed: true,
				MarkdownDescription: "Linux users written onto every node when the cluster is provisioned, each with the public keys " +
					"allowed to log in as that user. Up to " +
					fmt.Sprint(k0rdent.ClusterCreateRequestSshAccessMaxItems) +
					" users. Only public keys go here. Keys reach a node as it's provisioned, so SSH answers before " +
					"the cluster is `active`.\n\nA refresh reads the users the platform reports, so an import fills " +
					"this in and a difference from the configuration shows in the plan. Where the platform doesn't " +
					"report them, state keeps what the provider sent.\n\n**Changing it replaces the cluster**, " +
					"because the platform won't change a running cluster's users. Left out, it's read from the " +
					"platform and changes nothing, so an import without it plans clean. `[]` asks for no users. A " +
					"user's keys can go in `ssh_public_keys_wo` in place of its `ssh_public_keys`, so an import " +
					"with the same configuration plans clean too. The platform may omit users for an imported " +
					"cluster or one created by an earlier provider version. A change records the new configuration " +
					"without replacing the cluster. The existing users stay on the nodes, and the plan warns. To put new " +
					"users on such a cluster's nodes, set `allow_replace = true`, run `terraform apply -replace`, " +
					"then remove `allow_replace`.",
				Validators: []validator.Set{setvalidator.SizeAtMost(k0rdent.ClusterCreateRequestSshAccessMaxItems)},
				PlanModifiers: []planmodifier.Set{setplanmodifier.UseStateForUnknown(), keepRefsByUsername, setplanmodifier.RequiresReplaceIf(clusterSSHAccessRequiresReplace,
					"replaced when it changes, unless state has no record of the nodes' users",
					"replaced when it changes, unless state has no record of the nodes' users")},
				NestedObject: sshUserNestedObject(),
			},
			nameSSHPublicKeysWO:      sshPublicKeysWOAttribute(),
			createTokenAttribute:     createTokenSchemaAttribute(),
			adoptOnlyAttribute:       adoptOnlySchemaAttribute(),
			onDestroyBusyAttribute:   onDestroyBusySchemaAttribute(),
			onFailedAttribute:        onFailedSchemaAttribute(),
			onCreateTimeoutAttribute: onCreateTimeoutSchemaAttribute(),
		},
	}
	declareReplacementGuard(&resp.Schema, clusterTenantState)
}

func clusterSecurityGroupsAttribute() schema.ListAttribute {
	return schema.ListAttribute{
		Optional:    true,
		Computed:    true,
		ElementType: types.StringType,
		PlanModifiers: []planmodifier.List{
			listplanmodifier.UseStateForUnknown(),
		},
		Validators: []validator.List{
			listvalidator.SizeAtMost(k0rdent.ClusterCreateRequestSecurityGroupsMaxItems),
			listvalidator.UniqueValues(),
			describedList{listvalidator.ValueStringsAre(
				stringvalidator.LengthBetween(k0rdent.ClusterCreateRequestSecurityGroupsItemMinLength,
					k0rdent.ClusterCreateRequestSecurityGroupsItemMaxLength),
				stringvalidator.RegexMatches(pathSegment, "must be a security group id: lower-case "+
					"letters, digits and hyphens, starting with a letter and not ending with a hyphen"),
			), fmt.Sprintf("each security group ID uses lowercase letters, digits and hyphens. "+
				"Start with a letter and end with a letter or digit. Use %d to %d characters",
				k0rdent.ClusterCreateRequestSecurityGroupsItemMinLength,
				k0rdent.ClusterCreateRequestSecurityGroupsItemMaxLength)},
		},
		MarkdownDescription: "Ids of the security groups that filter this cluster's machines, in the order the fabric " +
			"applies them. Order is significant: a group listed earlier takes precedence over one listed " +
			"later, so reordering the list is a change. At most " +
			fmt.Sprint(k0rdent.ClusterCreateRequestSecurityGroupsMaxItems) +
			", each named once.\n\nChanging the list updates the cluster in place: the provider sends the new " +
			"list on its own and waits for the cluster to settle. The cluster is never replaced for it.\n\n" +
			"**Leaving it out and writing `[]` differ.** Left out, the provider sends nothing, never " +
			"detaches anything, and reads whatever groups the platform reports into state without treating " +
			"them as drift. Removing the attribute from a configuration that had set it therefore leaves " +
			"the groups attached. Written as `[]`, the provider detaches every group on the cluster, " +
			"including any attached outside Terraform.\n\nThe platform answers 422 for an unknown ID, an ID " +
			"in another project or a VPC's default group. It also returns 422 if no pool has a network " +
			"interface in a `nico`-backed VPC. A group a cluster holds can't be deleted until it is " +
			"detached.\n\nThese groups filter the machines' network interfaces, not the Kubernetes API " +
			"address.",
	}
}

func (r *clusterResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.meta = configureMeta(req.ProviderData, &resp.Diagnostics)
}

func (r *clusterResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	ctx = withClusterPlanRead(ctx)
	defer guardPlan(ctx, r, clusterTenantState, req, resp)
	modifyScopePlan(ctx, r.meta, req, resp)
	if r.planAdoptOnly(ctx, req, resp) {
		return
	}
	planUnconfiguredClusterMetadata(ctx, req, resp)
	refuseClusterTypeRegionMove(ctx, resp.Plan, &resp.Diagnostics, nameCluster)
	// The order of these calls and the no-op check matters: docs/design/cluster-resource.md.
	planNoChangeOverUnreadAttributes(req, resp)
	planTagsAll(ctx, r.meta, req, resp)
	if resp.Diagnostics.HasError() {
		return
	}
	checkConfiguredKeys(ctx, req, &resp.Diagnostics)
	planNoUsersWhenLeftOut(ctx, req, resp)
	warnUnrecordedSSHAccess(ctx, req, resp)
	replaceOnChangedKeys(ctx, req, resp)

	uid := heldUID(ctx, req.Private)
	record := loadCreateRecord(ctx, req.Private, uid)
	if !req.State.Raw.IsNull() && (req.Plan.Raw.IsNull() || len(resp.RequiresReplace) > 0) {
		warnOnBusyDestroy(ctx, req.State, record, &resp.Diagnostics)
	}
	if req.Plan.Raw.IsNull() && record.failed() {
		record.forgetFailure()
		resp.Diagnostics.Append(record.save(ctx, resp.Private)...)
	}
	if req.State.Raw.IsNull() || req.Plan.Raw.IsNull() {
		return // create or destroy; the framework already handles both
	}
	r.planClusterRecovery(ctx, req, resp, uid, record)
	planCreateTokenTag(ctx, req, resp, record)
	// resp.Plan, not req.Plan: the scope has just been resolved into it.
	if sameButOptIn(resp.Plan.Raw, req.State.Raw) {
		return // no-op
	}
	planSettledState(ctx, clusterStates.settle, req, resp)
	if inputsChanged(ctx, resp.Plan, req.State, []string{nameNodePool}, &resp.Diagnostics) ||
		bindingMoves(ctx, resp.Plan, req.State, &resp.Diagnostics) {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(nameNodeCount), types.Int64Unknown())...)
	}
	r.planVersionChange(ctx, req, resp)
	r.warnEmptyPoolScale(ctx, req, resp)
}

func (r *clusterResource) planAdoptOnly(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) bool {
	if resp.Plan.Raw.IsNull() || !isAdoptOnly(ctx, req.Config) {
		return false
	}
	found := r.checkAdoptOnly(ctx, resp.Plan, req.State, req.Config, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return true
	}
	planNoUsersWhenLeftOut(ctx, req, resp)
	if found != nil {
		r.checkAdoptCreatePlan(ctx, *found, resp.Plan, &resp.Diagnostics)
	}
	planAdoptedCluster(req, resp)
	return true
}

func clusterCreateKey(ctx context.Context, config tfsdk.Config, plan clusterModel, diags *diag.Diagnostics) createKey {
	key, ok := checkedCreateKey(plan.ID, true, nameCluster, diags)
	if !ok {
		return key
	}
	configuredToken := configuredCreateToken(ctx, config, diags)
	if diags.HasError() {
		return key
	}
	if !configuredToken.IsNull() {
		key.token = configuredToken.ValueString()
		key.durableToken = true
	}
	if plan.AdoptOnly.ValueBool() && !key.durableToken {
		diags.AddError("Adopt-only requires a create token",
			"Set a non-empty `create_token` to prove which interrupted create this configuration owns. No lookup or create was sent.")
	}
	return key
}

func clusterCreateBody(ctx context.Context, config tfsdk.Config, plan clusterModel, key createKey, diags *diag.Diagnostics) k0rdent.ClusterCreateRequest {
	body := k0rdent.ClusterCreateRequest{
		Id:          &key.id,
		ClusterType: clusterTypeCreateRef(plan.ClusterType.ValueString()),
	}
	md, fieldsDiags := plan.metadata().create(ctx)
	diags.Append(fieldsDiags...)
	body.DisplayName, body.Description, body.Tags = md.DisplayName, md.Description, key.tagged(md.Tags)

	pools, fieldsDiags := clusterPoolsFromModel(ctx, plan.NodePool)
	diags.Append(fieldsDiags...)
	if diags.HasError() {
		return body
	}
	overrides := make([]k0rdent.ClusterNodePoolCreateRequest, 0, len(pools))
	for _, id := range sortedKeys(pools) {
		count := pools[id]
		overrides = append(overrides, k0rdent.ClusterNodePoolCreateRequest{Id: id, NodeCount: &count})
	}
	if len(overrides) > 0 {
		body.NodePools = &overrides
	}
	groups, fieldsDiags := optionalStringList(ctx, plan.SecurityGroups)
	diags.Append(fieldsDiags...)
	if diags.HasError() {
		return body
	}
	if groups != nil && len(*groups) > 0 {
		body.SecurityGroups = groups
	}
	body.Storage = storageRequest(plan.StorageCeilingGiB)
	writeOnly, _, fieldsDiags := configuredWriteOnlyKeys(ctx, config)
	diags.Append(fieldsDiags...)
	body.SshAccess, fieldsDiags = sshAccessRequest(ctx, plan.SSHAccess, writeOnly)
	diags.Append(fieldsDiags...)
	return body
}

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

func (r *clusterResource) admitUpdate(ctx context.Context, req *resource.UpdateRequest, resp *resource.UpdateResponse) (u *clusterUpdate, _ context.Context, admitted bool) {
	var plan, state clusterModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return nil, ctx, false
	}
	if plan.AdoptOnly.ValueBool() {
		resp.Diagnostics.Append(resp.State.Set(ctx, planOverPrior(plan, state))...)
		return nil, ctx, false
	}
	if refuseUncheckedKeys(ctx, req.Private, &resp.Diagnostics) {
		return nil, ctx, false
	}
	target, ok := resolveScope(r.meta, state.Region, state.Project, &resp.Diagnostics)
	if !ok {
		return nil, ctx, false
	}
	held := heldUID(ctx, req.Private)
	record := loadCreateRecord(ctx, req.Private, held)
	u = &clusterUpdate{
		r: r, req: req, resp: resp,
		h:    heldCluster{r.meta.Client, target, state.ID.ValueString(), held},
		plan: plan, state: state, observed: state,
		record: record, loaded: record,
		unconfirmed: unconfirmedClusterCreate(state, held),
	}
	u.token, u.retag = record.tokenTagStale(ctx, req.Config)
	if u.retag && u.plan.TagsAll.IsUnknown() {
		var d diag.Diagnostics
		u.plan.TagsAll, d = r.meta.defaultTags().merge(ctx, u.plan.Tags)
		if resp.Diagnostics.Append(d...); resp.Diagnostics.HasError() {
			return u, ctx, false
		}
	}
	read := u.h.nowReader(func(ctx context.Context, a clusterAnswer) (clusterNow, error) {
		if a.kind == clusterAnother || a.kind == clusterNoUID {
			return clusterNow{}, a.identityError(ctx, "read before a resend")
		}
		return a.snapshot(), nil
	})
	ctx = u.h.withResendConfirm(ctx, read, "the cluster is gone")
	return u, ctx, u.preflight(ctx) && u.admitChange(ctx)
}

func (u *clusterUpdate) preflight(ctx context.Context) bool {
	_, metadataMayChange, _ := u.plan.metadata().patch(ctx, u.state.metadata())
	if metadataMayChange || !onlyProviderSettingsChanged(u.plan, u.state) || u.unconfirmed || u.retag {
		if !u.readConfirmed(ctx, true) {
			return false
		}
		u.record.observeTag(u.observed.uid, u.remoteToken)
	}
	u.retag = u.retag && u.h.uid != "" && u.remoteToken != u.token
	u.recordObserved(ctx)
	return true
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

func (r *clusterResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State)
	defer recordUpdatedOptIn(ctx, req, resp)
	if onlyOptIn(req) {
		return
	}
	ctx = trackSent(ctx)
	defer sentBeforeError(ctx, &resp.Diagnostics)
	u, confirmCtx, admitted := r.admitUpdate(ctx, &req, resp)
	if u == nil {
		return
	}
	ctx = confirmCtx
	defer func() {
		if u.record != u.loaded {
			resp.Diagnostics.Append(u.record.save(ctx, resp.Private)...)
		}
	}()
	if !admitted {
		return
	}

	resumed, done := u.finishPending(ctx)
	if done {
		return
	}
	outer := ctx
	ctx, cancel := withTimeout(ctx, u.plan.Timeouts.Update, r.meta.Wait.Timeout, &resp.Diagnostics)
	defer cancel()
	if resp.Diagnostics.HasError() {
		return
	}
	if u.write(ctx, outer, resumed) {
		u.readback(ctx)
	}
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

func (r *clusterResource) refuseExisting(ctx context.Context, plan tfsdk.Plan, config tfsdk.Config, diags *diag.Diagnostics) {
	if !replacementAllowed(ctx, config) {
		r.checkExistingCreate(ctx, plan, config, diags)
	}
}

func (r *clusterResource) checkExistingCreate(ctx context.Context, plan tfsdk.Plan, config tfsdk.Config, diags *diag.Diagnostics) {
	configuredToken := configuredCreateToken(ctx, config, diags)
	if diags.HasError() {
		return
	}
	var adoptOnly types.Bool
	var onCreate types.String
	diags.Append(plan.GetAttribute(ctx, path.Root(adoptOnlyAttribute), &adoptOnly)...)
	diags.Append(plan.GetAttribute(ctx, path.Root(onCreateTimeoutAttribute), &onCreate)...)
	if diags.HasError() {
		return
	}
	var a clusterAnswer
	found, ok := readPlanned(ctx, r.meta, plan, nameCluster, clusterResourceSuffix, func(target clusterTarget, id string) (string, bool, error) {
		a = readPlannedCluster(ctx, heldCluster{client: r.meta.Client, target: target, id: id})
		if !a.accepted() {
			return "", false, a.transport
		}
		return stateString(a.cluster.State), true, nil
	})
	if !ok {
		return
	}
	found.tagged, found.keeps = true, onCreate.ValueString() == createTimeoutKeeps
	r.reportExistingCreate(ctx, plan, diags, found, a, configuredToken, adoptOnly)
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

func onlyProviderSettingsChanged(plan, state clusterModel) bool {
	change, _ := classifyRefChange(plan.ClusterType.ValueString(), boundRef(state),
		k0rdent.ClusterState(state.State.ValueString()))
	return change == refUnchanged && plan.NodePool.Equal(state.NodePool) &&
		!securityGroupsChanged(plan, state) && !storageRaised(plan, state)
}
