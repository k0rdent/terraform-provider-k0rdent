package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/listvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/setvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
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
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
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
	return &clusterResource{}
}

func (m clusterModel) metadata() tenantMetadata {
	return tenantMetadata{
		DisplayName: m.DisplayName,
		Description: m.Description,
		Tags:        m.Tags,
		TagsAll:     m.TagsAll,
	}
}

type clusterNodePoolModel struct {
	NodeCount types.Int64 `tfsdk:"node_count"`
}

func clusterNodePoolObjectType() types.ObjectType {
	return types.ObjectType{AttrTypes: map[string]attr.Type{
		nameNodeCount: types.Int64Type,
	}}
}

func (r *clusterResource) Metadata(_ context.Context, _ resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = ResourceName(clusterResourceSuffix)
}

// UpgradeState migrates a state written at an earlier schema version. See
// state_history.go.
func (r *clusterResource) UpgradeState(context.Context) map[int64]resource.StateUpgrader {
	return stateHistories[clusterResourceSuffix].upgraders()
}

// MoveState accepts a `moved` block from the type this resource was
// registered under before the provider name settled.
func (r *clusterResource) MoveState(context.Context) []resource.StateMover {
	return stateHistories[clusterResourceSuffix].movers()
}

// Schema declares the resource.
//
// The surface is smaller than the API's, and each omission is a decision:
//
//   - `audit_policy`: write-only, and `Cluster` does not echo it, so it can't
//     be refreshed or drift-detected. `ssh_access` is reported at a path of its
//     own: see cluster_ssh_access.go.
//   - a configurable `kubernetes_version`: the contract says the request field
//     is "accepted for backwards compatibility … but ignored". The computed
//     `kubernetes_version` here reads the bound version and sends nothing.
//   - `health`: reverts to `unknown` at read time once a staleness boundary
//     passes, with no user action and no server event, so plans would go noisy
//     on their own.
//   - `updated_at`, `state_message`, `state_reason`, `runtime`,
//     `next_available_cluster_type_version`: each moves without a user write,
//     or is populated on some operations and not others, so storing one turns a
//     refresh into a diff.
func (r *clusterResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Version: stateHistories[clusterResourceSuffix].version(),
		MarkdownDescription: "A Kubernetes cluster, created from a ClusterType in a project.\n\n" +
			"Requires `region` and `project`, on the provider block or on this resource. " +
			"Create, scale and destroy are asynchronous on the platform; this resource waits for " +
			"each to settle, bounded by its `timeouts` block. Create and delete default to `" +
			shortDuration(DefaultLongOperationTimeout) + "`, the rest to the provider's `operation_timeout`.\n\n" +
			"A wait that times out, or a run that is interrupted, does not stop the operation, which keeps " +
			"running on the platform. By default a create that stops waiting fails, and Terraform taints " +
			"the cluster. `on_create_timeout = \"keep\"` instead records a timed-out create untainted with " +
			"the last lifecycle state it read, usually `creating`. A postcondition on that state can fail " +
			"the run, and the next apply waits for the same cluster. With `keep` or a `create_token`, an " +
			"interrupted create is recorded the same way. Otherwise, run `terraform untaint` " +
			"on it and then `terraform apply`, which waits for the same cluster. " +
			"A plan that would replace it instead warns before the approval, in whatever state the " +
			"platform reports, that applying it cancels what's still being built, or deletes the " +
			"cluster, and creates it again. A failed cluster's delete can fail too. " +
			"A create of an `id` the platform holds for a cluster without this provider's create token, " +
			"such as one made outside Terraform, is refused unless `allow_replace = true`. One with the " +
			"token passes, since only an apply can tell whether this state holds it: if another state " +
			"does, the create fails with \"already exists\" and nothing is deleted. " +
			"A destroy that stops waiting leaves the cluster in state, and the next `terraform destroy` " +
			"waits for the same delete without sending another. " +
			"A tainted cluster without the token, such as an imported one, refuses `terraform destroy` too, " +
			"since destroy runs that plan first: run `terraform untaint` on it, then `terraform destroy`. " +
			"If the state doesn't hold it, `terraform destroy -refresh=false` skips that plan. " +
			"A run killed before the create returns, such as by `kill -9` or a lost CI runner, saves no managed object. " +
			"The cluster keeps being built with nothing in state: `terraform destroy` finds nothing to " +
			"destroy. With the same durable `create_token` on the next apply, it adopts that cluster and " +
			"records its UID. A supplied durable token that doesn't match is refused without import advice. " +
			"If no durable token is configured and the name is taken, the provider can give a `terraform import` command.\n\n" +
			"A failed create retained with [`on_create_timeout = \"keep\"`](#on_create_timeout) is an exception " +
			"to the provider's replacement guard. It can plan replacement without `allow_replace` while its recorded " +
			"UID and failed create operation still match the platform. Terraform's own `-replace` and taint-driven " +
			"replacement are outside that guard.\n\n" +
			"The platform deletes a cluster only once nothing is running on it, so destroying one that " +
			"is still `creating` or `updating` " +
			"cancels that operation first and warns that it did, all within the delete timeout. A plan " +
			"that destroys the cluster, or replaces one that isn't tainted, warns before the approval too " +
			"when the last refresh saw the operation, because an operation cancelled that way does not " +
			"finish: a cancelled upgrade leaves the cluster `failed`. A plan that replaces a tainted " +
			"cluster warns from the platform's read, since Terraform doesn't show the provider the " +
			"tainted one. " +
			"Only a destroy cancels an operation, the one that starts an apply replacing the cluster " +
			"included, and `on_destroy_busy = \"wait\"` makes a destroy wait for the operation to finish " +
			"instead. To cancel it and keep the cluster, invoke the `" +
			ResourceName(clusterCancelOperationActionSuffix) + "` action.",
		Blocks: map[string]schema.Block{
			// Create, update and delete each wait on the platform, so each gets its
			// own default, create's and delete's longer. Read does not wait.
			nameTimeouts: hardwareTimeouts(ctx),
		},
		Attributes: map[string]schema.Attribute{
			nameRegion:  regionAttribute(),
			nameProject: projectAttribute(),
			"id":        hardwareIDAttribute("Cluster"),
			"uid":       uidAttribute(nameCluster),
			nameClusterType: schema.StringAttribute{
				Required: true,
				MarkdownDescription: "Reference to the ClusterType to create this cluster from, as returned in a " +
					"cluster type's `self_link`, for example `" + exampleClusterTypeRef + "`. " +
					"The `/versions/{id}` segment is optional: omit it to bind the ClusterType's " +
					"current version, include it to pin one. Both a path and an absolute URL are " +
					"accepted. Changing it to another ClusterType replaces the cluster.\n\n" +
					"Pinning a later `available` version of the same ClusterType upgrades the cluster " +
					"in place, one version per step: the plan says how many steps it takes, and the " +
					"apply waits out each before the next, skipping any `draft` or `deprecated` " +
					"version between. The update timeout bounds the whole apply. If a step fails, the " +
					"apply stops, state records the version the cluster reached, and nothing is " +
					"deleted. The platform does not retry an upgrade from `failed`, so while it " +
					"reports the cluster `failed`, pinning another version of its ClusterType is " +
					"refused, whatever `on_failed` and `allow_replace` say. That includes the " +
					"configuration after a failed step, until you set `cluster_type` back to the " +
					"version in `cluster_type_resolved`, the one the refusal names. Set `on_failed = \"keep\"` " +
					"too, or the next apply waits for the `failed` cluster, as `on_failed` says, and fails if " +
					"it stays `failed`. Pin the later " +
					"version again once the platform reports the cluster `active`.\n\n" +
					"Node count changes in the same apply are made before or after each step, " +
					"wherever the versions' node pool bounds admit them, since a scale is checked " +
					"against the version the cluster is on and an upgrade against the one it moves " +
					"to. A version change is refused when no order works, and for an earlier version, " +
					"one that isn't `available`, a version the ClusterType doesn't have, or a " +
					"BMaaS-only version in the way. A refused version change plans with the warning \"" +
					versionRefusal + "\", and the apply fails with it before changing anything on the " +
					"cluster. `terraform destroy` still works. See `cluster_type_resolved` for what the " +
					"platform bound." +
					knownGap("A tenant can't read the hardware or the image behind a ClusterType's machine types, "+
						"so choosing a ClusterType for its hardware means writing one an operator named."),
				PlanModifiers: []planmodifier.String{clusterTypeVersionGuard()},
				Validators:    []validator.String{clusterTypeRefForm, clusterTypeVersionRef},
			},
			"cluster_type_resolved": schema.StringAttribute{
				Computed: true,
				MarkdownDescription: "The `clusterType` value the platform returned, verbatim. " +
					"It may differ from `cluster_type`: the platform may resolve an unversioned " +
					"reference to a pinned `/versions/{id}` one, and it may answer with a path " +
					"where an absolute URL was given. This attribute exists so that resolution is " +
					"visible in state rather than hidden by the provider's comparison.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			nameKubernetesVersion: schema.StringAttribute{
				Computed: true,
				MarkdownDescription: "The Kubernetes version the bound ClusterType version carries, " +
					"such as `v1.35.1+k0s.0`, read from that version's `k8s.k0sVersion`. It's read-only: " +
					"the platform versions a cluster by its ClusterType version and ignores a declared " +
					"Kubernetes version, so pinning `cluster_type` to a later version is how it changes. " +
					"A plan that upgrades shows the version the upgrade reaches. It's the version the " +
					"cluster is bound to, not a reading of what runs: while an upgrade rolls out, the " +
					"`" + ResourceName(clusterDataSourceSuffix) + "` data source's `control_plane_version` " +
					"is what the control plane runs. Null when the bound version carries no Kubernetes " +
					"configuration, or the platform no longer finds it.",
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
			// Optional+Computed. A pool this map does not name is not drift-checked,
			// since the platform creates it from the ClusterType and Terraform has
			// no configured value to compare. Left out, Terraform proposes null
			// rather than the prior value, so without UseStateForUnknown every
			// plan would be an update.
			nameNodePool: schema.MapNestedAttribute{
				Optional:      true,
				Computed:      true,
				PlanModifiers: []planmodifier.Map{mapplanmodifier.UseStateForUnknown()},
				MarkdownDescription: "Per-pool node counts, keyed by the ClusterType node pool's id.\n\n" +
					"This is a **sparse override set**, not the full pool list. The platform " +
					"creates one pool for every pool on the bound ClusterType version, using " +
					"each pool's default count where this map does not name it, so naming one pool " +
					"here does not remove the others. A pool named here is managed by Terraform: " +
					"changing its count scales the cluster. A pool left out is left to the " +
					"ClusterType's default and is not drift-checked.\n\n" +
					"Omit the attribute entirely and the platform's counts are read " +
					"into state as-is." +
					knownGap("A pool's machine type is readable only as a name, not as hardware, "+
						"so choosing a pool for its hardware means writing its id as a literal."),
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
			// Both keep their state value here so that ModifyPlan can see a no-op,
			// and can then decide what a change can move.
			nameNodeCount: schema.Int64Attribute{
				Computed:            true,
				MarkdownDescription: "Total nodes across every pool the cluster has, as reported by the platform.",
				PlanModifiers:       []planmodifier.Int64{int64planmodifier.UseStateForUnknown()},
			},
			nameState: schema.StringAttribute{
				Computed: true,
				MarkdownDescription: "Lifecycle state as last read. This resource waits for a settled state, " +
					"so it is normally `active`. A plan on a cluster the platform reports `failed` warns with " +
					"the platform's reason, and plans an update that waits for the cluster to come back " +
					"unless `on_failed` is `keep`. A failed create retained with " +
					"[`on_create_timeout = \"keep\"`](#on_create_timeout) is an exception to the provider's replacement guard. " +
					"It can plan replacement without `allow_replace` while its recorded UID and failed create operation " +
					"still match the platform.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			nameSelfLink: schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "Platform-defined reference to this cluster.",
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			// An update plans the one state holds, since nothing this
			// resource changes moves the control plane's address. A null
			// plans as unknown, so one published during the update lands.
			nameAPIEndpoint: schema.StringAttribute{
				Computed: true,
				MarkdownDescription: apiEndpointDescription() + " A refresh reads it from the platform, so a URL " +
					"that appears after the create, or changes later, reaches state without planning a change " +
					"to the cluster.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseNonNullStateForUnknown()},
			},
			"vpc": schema.StringAttribute{
				Computed: true,
				MarkdownDescription: "Id of the VPC this cluster brought with it. Name the VPC through " +
					"this rather than a data source: it stays known while the cluster changes, so " +
					"a peering or a security-group binding that names it is not replaced. A peering takes it " +
					"as `vpc`, and a peering in this project that points at it takes it as `remote_vpc`.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			nameSecurityGroups:    clusterSecurityGroupsAttribute(),
			nameStorageCeilingGiB: storageCeilingAttribute(),
			nameSSHAccess: schema.SetNestedAttribute{
				Optional: true,
				Computed: true,
				MarkdownDescription: "Linux users written onto every node when the cluster is provisioned, each " +
					"with the public keys allowed to log in as that user. Up to " +
					fmt.Sprint(k0rdent.ClusterCreateRequestSshAccessMaxItems) + " users. Only public keys go " +
					"here. Keys reach a node as it's provisioned, so SSH answers before the cluster is `active`.\n\n" +
					"A refresh reads the users the platform reports, so an import fills this in and a " +
					"difference from the configuration shows in the plan. Where the platform doesn't report " +
					"them, state keeps what the provider sent.\n\n" +
					"**Changing it replaces the cluster**, because the platform won't change a running cluster's users. " +
					"Left out, it's read from the platform and changes nothing, so an import without it plans " +
					"clean. `[]` asks for no users. A user's keys can go in `ssh_public_keys_wo` in place of its " +
					"`ssh_public_keys`, so an import with the same configuration plans clean too. " +
					"Where the platform doesn't report the users, a cluster that was imported, or created by an " +
					"earlier version of the provider, has no record of them: a change is recorded without " +
					"replacing anything, the nodes keep the users they have, and the plan warns. To put new users " +
					"on such a cluster's nodes, set `allow_replace = true`, run `terraform apply -replace`, then " +
					"remove `allow_replace`.",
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

// clusterSecurityGroupsAttribute is the cluster's own security-group binding.
//
// A List and not a Set, because the contract says the order "is significant and
// preserved end to end" and a group listed earlier takes precedence, so
// reordering two groups is a real change.
//
// Optional and Computed, like `node_pool`, so that leaving it out and writing
// `[]` mean what they do on the API ("Sending `[]` detaches everything. Omitting
// the field changes nothing"). Left out, nothing is ever sent and the platform's
// groups are read into state without being drift, and removing the attribute
// leaves them attached. Written as a list, a difference from the platform is
// drift and a change is one PATCH of the field on its own, then a wait. Written
// as `[]`, the update detaches every group, whoever attached it. Optional
// without Computed would read an unset attribute as "attach nothing" and detach
// groups this configuration never named.
//
// A group deleted outside Terraform does not leave the plan stuck: the platform
// refuses to delete a group a cluster holds, answering 409 CONFLICT_IN_USE and
// naming the cluster.
func clusterSecurityGroupsAttribute() schema.ListAttribute {
	return schema.ListAttribute{
		Optional:    true,
		Computed:    true,
		ElementType: types.StringType,
		PlanModifiers: []planmodifier.List{
			listplanmodifier.UseStateForUnknown(),
		},
		Validators: []validator.List{
			// Each one a plan-time copy of a 422 the platform answers.
			listvalidator.SizeAtMost(k0rdent.ClusterCreateRequestSecurityGroupsMaxItems),
			listvalidator.UniqueValues(),
			describedList{listvalidator.ValueStringsAre(
				stringvalidator.LengthBetween(k0rdent.ClusterCreateRequestSecurityGroupsItemMinLength,
					k0rdent.ClusterCreateRequestSecurityGroupsItemMaxLength),
				stringvalidator.RegexMatches(pathSegment, "must be a security group id: lower-case "+
					"letters, digits and hyphens, starting with a letter and not ending with a hyphen"),
			), fmt.Sprintf("each security group id must be lower-case letters, digits and hyphens, starting "+
				"with a letter, not ending with a hyphen, and from %d to %d characters long",
				k0rdent.ClusterCreateRequestSecurityGroupsItemMinLength,
				k0rdent.ClusterCreateRequestSecurityGroupsItemMaxLength)},
		},
		MarkdownDescription: "Ids of the security groups that filter this cluster's machines, in the " +
			"order the fabric applies them. Order is significant: a group listed earlier takes " +
			"precedence over one listed later, so reordering the list is a change. At most " +
			fmt.Sprint(k0rdent.ClusterCreateRequestSecurityGroupsMaxItems) + ", " +
			"each named once.\n\n" +
			"Changing the list updates the cluster in place: the provider sends the new list on its " +
			"own and waits for the cluster to settle. The cluster is never replaced for it.\n\n" +
			"**Leaving it out and writing `[]` differ.** Left out, the provider sends nothing, never " +
			"detaches anything, and reads whatever groups the platform reports into state without " +
			"treating them as drift. Removing the attribute from a configuration that had set it " +
			"therefore leaves the groups attached. Written as `[]`, the provider detaches every " +
			"group on the cluster, including any attached outside Terraform.\n\n" +
			"The platform answers 422 when an id is unknown or in another project, when it names a " +
			"VPC's platform-managed default group, or when no node pool on the cluster type has an " +
			"interface on a network in a `nico`-backed VPC for the groups to go on. A group a cluster " +
			"holds can't be deleted until it is detached.\n\n" +
			"These groups filter the machines' network interfaces, not the Kubernetes API address.",
	}
}

func (r *clusterResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.meta = configureMeta(req.ProviderData, &resp.Diagnostics)
}

// ModifyPlan marks the volatile computed attributes unknown when, and only when,
// something that moves them is changing.
//
// Terraform rejects an apply whose result differs from a known planned value
// ("Provider produced inconsistent result after apply"), so a computed attribute
// that can move has to be planned as unknown. Doing that unconditionally would
// make an unchanged resource plan as an in-place update with `node_count`
// "known after apply", so the no-op check comes first. Past it, `node_count` goes
// unknown only for a scale or an upgrade, and `state` keeps a settled value
// (plan_known.go).
func (r *clusterResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	ctx = withClusterPlanRead(ctx)
	defer guardPlan(ctx, r, clusterTenantState, req, resp)
	// Runs on every plan, create included: the resolved scope has to reach state.
	modifyScopePlan(ctx, r.meta, req, resp)
	if r.planAdoptOnly(ctx, req, resp) {
		return
	}
	planUnconfiguredClusterMetadata(ctx, req, resp)
	// After the scope resolves the region, so a cluster type from another
	// region is refused here rather than by the create.
	refuseClusterTypeRegionMove(ctx, resp.Plan, &resp.Diagnostics, nameCluster)
	// Before planTagsAll, which plans `tags_all` unknown for default tags
	// not known yet: that one is a change.
	planNoChangeOverUnreadAttributes(req, resp)
	// Before the no-op check below: a change to the provider's default_tags
	// is a change to this cluster, though nothing in its configuration moved.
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
	// A configured token the held cluster's tag doesn't carry is a change,
	// though nothing in state moved (cluster_token_tag.go).
	planCreateTokenTag(ctx, req, resp, record)
	// resp.Plan, not req.Plan: the scope has just been resolved into it.
	if sameButOptIn(resp.Plan.Raw, req.State.Raw) {
		return // no-op
	}
	planSettledState(ctx, clusterStates.settle, req, resp)
	// The total over every pool, the ones the configuration doesn't name
	// included, so only a scale or a new ClusterType version moves it. A
	// rename, new tags or new security groups leave it as it is, and so does
	// `cluster_type` spelling the version already bound, as it does after an
	// import.
	if inputsChanged(ctx, resp.Plan, req.State, []string{nameNodePool}, &resp.Diagnostics) ||
		bindingMoves(ctx, resp.Plan, req.State, &resp.Diagnostics) {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(nameNodeCount), types.Int64Unknown())...)
	}
	r.planVersionChange(ctx, req, resp)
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

func (r *clusterResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	defer recordOptIn(ctx, req.Plan, &resp.State, &resp.Diagnostics)
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State)
	var plan clusterModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	target, ok := resolveScope(r.meta, plan.Region, plan.Project, &resp.Diagnostics)
	if !ok {
		return
	}
	ctx, cancel := withTimeout(ctx, plan.Timeouts.Create, clusterStates.timeout(r.meta.Wait), &resp.Diagnostics)
	defer cancel()
	if resp.Diagnostics.HasError() {
		return
	}

	key, ok := clusterCreateKeyForPlan(ctx, req.Config, plan, &resp.Diagnostics)
	if !ok {
		return
	}
	body := clusterCreateBodyForPlan(ctx, req.Config, plan, key, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}

	// Only reads report `nextAvailableClusterTypeVersion`. Mutation bodies also carry transient pool counts.
	// A service 504 naming `details[].metadata.clusterId` proves the create persisted.
	var observed clusterCreateObservation
	if key.durableToken {
		observed.token = key.token
	}
	timeoutID := timeoutMetadataID("clusterId")
	create := convergingCreate{
		key:          key,
		kind:         nameCluster,
		what:         "create the cluster",
		resourceName: ResourceName(clusterResourceSuffix),
		importID:     scopedImportID(target),
		send: func(ctx context.Context) createAnswer {
			created, err := r.meta.Client.CreateClusterWithResponse(ctx, target.region, target.project, body)
			if err != nil {
				return createAnswer{err: err}
			}
			a := createAnswer{resp: created.HTTPResponse, body: created.Body}
			if created.JSON201 != nil {
				a.id, a.uid = created.JSON201.Id, uidOf(created.JSON201.Uid)
				if a.id == "" || a.id == key.id {
					observed.seeCreate(*created.JSON201)
				}
			}
			observed.createdHere = statusOf(a.resp)/100 == 2 || timeoutID(a.resp, a.body) == key.id
			return a
		},
		lookup:    clusterCreateLookup(heldCluster{client: r.meta.Client, target: target}, &observed),
		timeoutID: timeoutID,
		// Placing the hosted control plane, or an address pool, changed while the
		// create ran. The contract says to retry the create.
		retryOn:   []string{conflictVersion},
		retryWait: r.meta.Wait,
	}
	r.finishClusterCreate(ctx, create, target, req.Plan, plan, &observed, resp)
	if resp.Diagnostics.HasError() {
		keepDestroySettings(ctx, plan, &resp.State, &resp.Diagnostics)
	}
	// An adopt-only plan was compared at plan time. A plain create can only tell at apply that it adopted.
	if !plan.AdoptOnly.ValueBool() && !observed.createdHere && key.durableToken {
		refuseAdoptedDrift(create, req.Plan, &resp.State, &resp.Diagnostics)
	}
	// Recorded whenever the cluster is in state, tainted included, since the
	// create carried the users either way.
	if !resp.State.Raw.IsNull() {
		resp.Diagnostics.Append(recordSSHAccess(ctx, resp.Private)...)
		resp.Diagnostics.Append(saveFingerprints(ctx, resp.Private, fingerprintsOf(sentKeys(body.SshAccess)))...)
	}
}

func clusterCreateKeyForPlan(ctx context.Context, config tfsdk.Config, plan clusterModel, diags *diag.Diagnostics) (createKey, bool) {
	key, err := newCreateKey(plan.ID, true)
	if err != nil {
		addCreateKeyError(diags, nameCluster, err)
		return key, false
	}
	configuredToken := configuredCreateToken(ctx, config, diags)
	if diags.HasError() {
		return key, false
	}
	if !configuredToken.IsNull() {
		key.token = configuredToken.ValueString()
		key.durableToken = true
	}
	if plan.AdoptOnly.ValueBool() && !key.durableToken {
		diags.AddError("Adopt-only requires a create token",
			"Set a non-empty `create_token` to prove which interrupted create this configuration owns. No lookup or create was sent.")
		return key, false
	}
	return key, true
}

func clusterCreateBodyForPlan(ctx context.Context, config tfsdk.Config, plan clusterModel, key createKey, diagnostics *diag.Diagnostics) k0rdent.ClusterCreateRequest {
	body := k0rdent.ClusterCreateRequest{
		Id:          &key.id,
		ClusterType: clusterTypeCreateRef(plan.ClusterType.ValueString()),
	}
	md, diags := plan.metadata().create(ctx)
	diagnostics.Append(diags...)
	body.DisplayName, body.Description, body.Tags = md.DisplayName, md.Description, key.tagged(md.Tags)

	pools, diags := clusterPoolsFromModel(ctx, plan.NodePool)
	diagnostics.Append(diags...)
	if diagnostics.HasError() {
		return body
	}
	if len(pools) > 0 {
		overrides := make([]k0rdent.ClusterNodePoolCreateRequest, 0, len(pools))
		for _, id := range sortedKeys(pools) {
			count := pools[id]
			overrides = append(overrides, k0rdent.ClusterNodePoolCreateRequest{Id: id, NodeCount: &count})
		}
		body.NodePools = &overrides
	}
	// Only a list with entries goes on the create. Left out, the platform
	// starts the cluster with none, which is also what `[]` asks for, so
	// sending `[]` would say nothing more.
	groups, diags := optionalStringList(ctx, plan.SecurityGroups)
	diagnostics.Append(diags...)
	if diagnostics.HasError() {
		return body
	}
	if groups != nil && len(*groups) > 0 {
		body.SecurityGroups = groups
	}
	body.Storage = storageRequest(plan.StorageCeilingGiB)
	writeOnly, _, diags := configuredWriteOnlyKeys(ctx, config)
	diagnostics.Append(diags...)
	body.SshAccess, diags = sshAccessRequest(ctx, plan.SSHAccess, writeOnly)
	diagnostics.Append(diags...)
	return body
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
		addAnotherObject(&resp.Diagnostics, nameCluster, h.id, h.uid, a.uid,
			!record.recoversUnattended(prior.OnCreateTimeout) && !prior.AdoptOnly.ValueBool())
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
	state, diags := r.model(ctx, target, *a.cluster, prior)
	if resp.Diagnostics.Append(diags...); resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(recordUID(ctx, resp.Private, a.uid)...)
	if prior.ClusterType.IsNull() {
		state.ClusterType = importedClusterTypeRef(ctx, r.meta, target.region, state.ClusterType)
	}
	read, reported, diags := r.readSSHAccess(ctx, target, state.ID.ValueString(), prior.SSHAccess)
	resp.Diagnostics.Append(diags...)
	// A delete releases the users, and a failed teardown leaves them gone.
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
	// Query's import-and-read projection has no private state to save.
	if resp.Private != nil && a.uid != "" {
		record.UID = a.uid
		record.observeTag(a.uid, state.createToken)
		if state.State.ValueString() == string(k0rdent.ClusterStateActive) {
			record.forgetFailure()
		}
		resp.Diagnostics.Append(record.save(ctx, resp.Private)...)
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

// clusterUpdate is one Update's own: its request and response, the held
// cluster, the plan, state as last recorded, the latest read (observed), and
// the create record it saves when that moved from what was loaded. Everything
// that reads or moves them takes this one value by pointer, so nothing works
// on a stale copy. token is the configured create token, remoteToken the
// held cluster's tag at the latest read, and retag says the tag is written.
// The writes set metadataChanged when the metadata PATCH goes, queued when a
// change went that the platform works on after answering, and leftFailed when
// the PATCH left a `failed` cluster `failed`.
type clusterUpdate struct {
	r                  *clusterResource
	req                *resource.UpdateRequest
	resp               *resource.UpdateResponse
	h                  heldCluster
	plan               clusterModel
	state, observed    clusterModel
	record, loaded     createRecord
	unconfirmed, retag bool
	token, remoteToken string

	metadataChanged, queued, leftFailed bool
}

// admitUpdate runs everything that can refuse an Update before anything is
// waited for or sent, in this order: the adopt-only exit, unchecked keys, the
// scope, the preflight read's identity, a lowered storage ceiling and an
// inadmissible version. u is nil when the Update ends before the create record
// is loaded. The context it answers confirms a resend with a read. admitted
// says the Update goes on.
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
	// A configured token the held cluster's tag didn't carry at the plan's
	// read. Its plan left `tags_all` unknown, which is the merge again here.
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

// preflight reads the cluster before an Update that may send something,
// checking it's still the held one, and records the read as state.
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

// admitChange refuses, under the update's timeout, a change the platform would
// refuse part way through.
func (u *clusterUpdate) admitChange(ctx context.Context) bool {
	resp := u.resp
	refusalCtx, refusalCancel := withTimeout(ctx, u.plan.Timeouts.Update, u.r.meta.Wait.Timeout, &resp.Diagnostics)
	defer refusalCancel()
	if resp.Diagnostics.HasError() {
		return false
	}

	// A ceiling unknown at plan time got past neverLowered. Lower than the
	// cluster's, it's refused before anything is sent, since the platform
	// would refuse it and sending the rest would leave half an update.
	if from, to, lowered := storageLowered(u.plan, u.state); lowered {
		addLoweredCeilingError(&resp.Diagnostics, from, to)
		return false
	}
	// The plan only warns about a version change the apply refuses, so it's
	// refused here, before any write or resume wait.
	return !u.r.refuseVersionChange(refusalCtx, u.h.target, u.h.id, u.plan, u.state, u.req.Private, &resp.Diagnostics)
}

// readConfirmed reads the cluster and keeps the read as observed when it's
// still the held one. A failed initial read records the plan over the state.
func (u *clusterUpdate) readConfirmed(ctx context.Context, initial bool) bool {
	resp := u.resp
	got, found, ds := u.r.projectAnswer(ctx, u.h.target, u.h.get(ctx), u.state, "update preflight", "read the cluster before updating it")
	if resp.Diagnostics.Append(ds...); resp.Diagnostics.HasError() {
		if initial {
			resp.Diagnostics.Append(resp.State.Set(ctx, clusterUpdateResult(u.plan, u.state))...)
		}
		return false
	}
	if !found {
		addClusterIdentityError(ctx, &resp.Diagnostics)
		return false
	}
	u.observed, u.remoteToken = got, got.createToken
	return true
}

// recordObserved records the latest read as state, in the request the resume
// reads and in the response.
func (u *clusterUpdate) recordObserved(ctx context.Context) {
	u.state = clusterUpdateSettings(u.plan, u.observed)
	u.resp.Diagnostics.Append(u.req.State.Set(ctx, &u.state)...)
	u.resp.Diagnostics.Append(u.resp.State.Set(ctx, clusterUpdateResult(u.plan, u.state))...)
}

// confirm reads the cluster again and records it, before a write that needs
// the cluster as it is now.
func (u *clusterUpdate) confirm(ctx context.Context) bool {
	if !u.readConfirmed(ctx, false) {
		return false
	}
	u.recordObserved(ctx)
	return true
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

// write sends what the plan changed, in this order: the metadata PATCH, the
// security groups' PATCH, a raised storage ceiling, then the upgrade route or
// a scale of the existing binding, and waits for the cluster to settle. A plan
// that sends nothing finishes a resume under outer, or records the plan. write
// says the readback follows.
func (u *clusterUpdate) write(ctx, outer context.Context, resumed resumable[clusterModel]) bool {
	// Two different operations, chosen by what moved. `updateCluster` carries
	// the metadata fields; node counts go through `scaleCluster`, which is a
	// separate operation with its own validation.
	md, metadataChanged, diags := u.plan.metadata().patch(ctx, u.state.metadata())
	u.resp.Diagnostics.Append(diags...)
	if u.resp.Diagnostics.HasError() {
		return false
	}
	u.metadataChanged = metadataChanged || u.retag

	// Switching `on_destroy_busy` to cancel must not wait out the operation it would cancel.
	if !u.metadataChanged && onlyProviderSettingsChanged(u.plan, u.state) {
		// A create still running, or a `failed` the plan waits on, is the
		// exception, as below: the plan promised that wait, such as the first
		// after an import.
		u.sendNothing(ctx, outer, resumed)
		return false
	}

	// The preflight, or the confirm after a resume, read the model md was
	// computed from, with nothing sent or waited for since.
	if !u.writeMetadata(ctx, md) || !u.writeSecurityGroups(ctx) || !u.writeStorage(ctx) || !u.upgradeOrScale(ctx) {
		return false
	}

	// Nothing went to the platform, such as a node_pool that stops naming a pool,
	// which an import makes common, so waiting would sit out a change that was never
	// sent. A create, or a `failed` the plan waits on, is the exception: the plan
	// promised that wait. A changed `on_destroy_busy` never waits, as above.
	if !u.queued && !u.metadataChanged {
		u.sendNothing(ctx, outer, resumed)
		return false
	}
	return u.awaitWrites(ctx)
}

// sendNothing ends an Update that sends nothing. It finishes a resume the plan
// promised, unless `on_destroy_busy` changed, or else records the plan over
// the state.
func (u *clusterUpdate) sendNothing(ctx, outer context.Context, resumed resumable[clusterModel]) {
	// Under the create's timeout, as a resume is, not the update's.
	if u.plan.OnDestroyBusy.Equal(u.state.OnDestroyBusy) && resumed.finish(outer, *u.req, u.resp) {
		return
	}
	next := planOverPrior(u.plan, u.state)
	u.resp.Diagnostics.Append(u.resp.State.Set(ctx, &next)...)
}

// writeMetadata sends md as the metadata PATCH when the metadata or the create
// token's tag changed, and notes whether it left a `failed` cluster `failed`.
func (u *clusterUpdate) writeMetadata(ctx context.Context, md metadataFields) bool {
	if !u.metadataChanged {
		return true
	}
	resp := u.resp
	// A PATCH's tags replace the platform's. The create token isn't in
	// state, so it's read back and sent with them, or the configured one
	// when the tag is being written.
	switch {
	case u.retag:
		tags := md.Tags
		if tags == nil {
			// The plan names no tags, so the platform's own go back as
			// they are.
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
	body := k0rdent.ClusterUpdateRequest{
		DisplayName: md.DisplayName,
		Description: md.Description,
		Tags:        md.Tags,
	}

	updated, err := u.r.meta.Client.UpdateClusterWithResponse(ctx, u.h.target.region, u.h.target.project, u.h.id, body)
	// 200 for the synchronous fields, 202 when the platform queues a
	// workflow. Checking only JSON200 breaks on the async path with a nil
	// that looks like a malformed body.
	if err != nil || (updated.JSON200 == nil && updated.JSON202 == nil) {
		httpResp, respBody := updated.HTTPResult()
		addAPIError(&resp.Diagnostics, "update the cluster", httpResp, respBody, err)
		return false
	}
	noteSent(ctx, "metadata update")
	// The platform leaves a `failed` cluster `failed` through this PATCH.
	// One that failed since the plan read it is still waited on, which
	// reports why.
	u.leftFailed = u.state.State.ValueString() == string(k0rdent.ClusterStateFailed) &&
		updated.JSON200 != nil && updated.JSON200.State != nil &&
		*updated.JSON200.State == k0rdent.ClusterStateFailed
	return true
}

// writeSecurityGroups sends changed security groups, confirming the cluster
// first.
func (u *clusterUpdate) writeSecurityGroups(ctx context.Context) bool {
	// The security groups go second, as a PATCH of their own: the platform
	// answers 422 to `securityGroups` sent alongside any other field. The
	// change is asynchronous, so it is waited out before a scale or an
	// upgrade, which would otherwise meet a cluster that is `updating`.
	if !securityGroupsChanged(u.plan, u.state) {
		return true
	}
	if !u.confirm(ctx) {
		return false
	}
	u.queued = true
	u.resp.Diagnostics.Append(u.r.setSecurityGroups(ctx, u.h, u.plan.SecurityGroups)...)
	return !u.resp.Diagnostics.HasError()
}

// writeStorage sends a raised storage ceiling, confirming the cluster first.
func (u *clusterUpdate) writeStorage(ctx context.Context) bool {
	// The storage ceiling goes after the groups, which are waited out, since
	// a raise is refused while the cluster isn't `active`. The platform
	// refuses `storage` alongside `securityGroups` in any case.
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

// upgradeOrScale confirms the cluster after any earlier write, then takes the
// upgrade route or scales the existing binding.
func (u *clusterUpdate) upgradeOrScale(ctx context.Context) bool {
	resp := u.resp
	if (u.metadataChanged || u.queued) && !u.confirm(ctx) {
		return false
	}
	// refuseVersionChange stopped a refRefused change before anything was
	// sent, so one never reaches here. Were it to, the upgrade waits on the
	// cluster and reports what it finds.
	switch change, _ := classifyRefChange(u.plan.ClusterType.ValueString(), boundRef(u.state),
		k0rdent.ClusterState(u.state.State.ValueString())); change {
	case refUpgrade, refRefused:
		// The upgrade makes the node count changes too, each before or after
		// the step whose bounds admit it.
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

// awaitWrites waits for the cluster to settle after the writes.
func (u *clusterUpdate) awaitWrites(ctx context.Context) bool {
	// Metadata alone on a `failed` cluster has nothing to wait for.
	if u.queued || !u.leftFailed {
		if err := u.r.waitForCluster(ctx, u.h, "the cluster to finish updating", u.h.reader("update poll")); err != nil {
			addClusterWaitError(&u.resp.Diagnostics, "The cluster did not settle after the change", changeKeepsRunning, err)
			return false
		}
	}
	return true
}

// readback reads the settled cluster and records it as state.
func (u *clusterUpdate) readback(ctx context.Context) {
	r, resp := u.r, u.resp
	// After an upgrade, state holds what its last pass read, the Kubernetes
	// version included, so the version isn't read twice.
	prior := recordedOver(ctx, u.plan, &resp.State)
	next, found, diags, err := settledRead(ctx, u.plan.State, clusterStates.settle,
		func(ctx context.Context) (clusterModel, bool, diag.Diagnostics) {
			return r.projectAnswer(ctx, u.h.target, u.h.get(ctx), prior, "final readback", "read the cluster")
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
		// Local: the provider's conclusion from two calls, as in createFinish.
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

// The API rejects unchanged counts, unknown pools, and mixing increases with decreases.
func poolChanges(want, have map[string]int) (up, down k0rdent.ClusterScaleRequest) {
	for _, poolID := range sortedKeys(want) {
		wanted := want[poolID]
		current, known := have[poolID]
		if known && current == wanted {
			continue
		}
		entry := zeroElem(up.NodePools)
		entry.Id = poolID
		entry.NodeCount = wanted
		if known && wanted < current {
			down.NodePools = append(down.NodePools, entry)
		} else {
			up.NodePools = append(up.NodePools, entry)
		}
	}
	return up, down
}

// scaleEach sends each non-empty request in turn, waiting each out before the
// next: a second request against a running workflow is answered 409.
func (r *clusterResource) scaleEach(ctx context.Context, h heldCluster, requests ...k0rdent.ClusterScaleRequest) diag.Diagnostics {
	var diags diag.Diagnostics
	for _, body := range requests {
		if len(body.NodePools) == 0 {
			continue
		}
		diags.Append(r.scaleOnce(ctx, h, body)...)
		if diags.HasError() {
			return diags
		}
	}
	return diags
}

func (r *clusterResource) scaleOnce(ctx context.Context, h heldCluster, body k0rdent.ClusterScaleRequest) diag.Diagnostics {
	var diags diag.Diagnostics

	var scaled *k0rdent.ScaleClusterResponse
	err := awaitAdmitted(ctx, r.meta.Wait, "the cluster to admit the scale",
		func(ctx context.Context) (*http.Response, []byte, error) {
			var err error
			scaled, err = r.meta.Client.ScaleClusterWithResponse(ctx, h.target.region, h.target.project, h.id, body)
			if err != nil {
				return nil, nil, err
			}
			return scaled.HTTPResponse, scaled.Body, nil
		},
		func(ctx context.Context, resp *http.Response, raw []byte) (bool, *k0rdent.APIError, error) {
			if scaled.JSON200 != nil {
				return true, nil, nil
			}
			checked := k0rdent.CheckResponse(resp, raw)
			var refusal *k0rdent.APIError
			if errors.As(checked, &refusal) && scaleMayRetry(refusal, func() (k0rdent.ClusterState, bool) {
				a := h.get(ctx)
				if !a.accepted() || a.cluster.State == nil {
					return "", false
				}
				return *a.cluster.State, true
			}) {
				return false, refusal, nil
			}
			if checked == nil {
				checked = answeredWithout(resp, nameCluster)
			}
			return false, nil, checked
		})
	if err != nil {
		addWaitError(&diags, "Could not scale the cluster", err)
		return diags
	}
	noteSent(ctx, "scale request")
	if err := r.waitForCluster(ctx, h, "the cluster to finish scaling", h.reader("scale poll")); err != nil {
		addClusterWaitError(&diags, "The cluster did not settle after scaling", changeKeepsRunning, err)
		return diags
	}
	execution := ""
	if scaled.JSON200 != nil {
		execution = snapshotOfCluster(*scaled.JSON200).execution
	}
	if a := h.get(ctx); a.accepted() && a.cluster != nil {
		addScaleCancelledError(&diags, execution, body, *a.cluster)
	}
	return diags
}

// addScaleCancelledError reports a scale that settled `active` because it was
// cancelled. API v1.3.1 settles a scale stopped before it changed the cluster
// `active`, with its old counts and its operation reading `cancelled`, so the
// wait ends as if it had landed. Only someone else's cancel does that: the
// provider never cancels a scale it waits for. Without this, the read-back's
// old counts reach state against the plan's new ones, which Terraform reports
// as a provider bug. The error leaves state at what the platform has, as any
// failed change does.
func addScaleCancelledError(diags *diag.Diagnostics, execution string, body k0rdent.ClusterScaleRequest, after k0rdent.Cluster) {
	now := snapshotOfCluster(after)
	if now.status != k0rdent.OperationStatusCancelled || (execution != "" && now.execution != execution) {
		return
	}
	counts := map[string]int{}
	for _, pool := range after.NodePools {
		counts[pool.Id] = pool.NodeCount
	}
	var pools []string
	for _, want := range body.NodePools {
		pools = append(pools, fmt.Sprintf("%d node(s) in `%s`, not %d", counts[want.Id], want.Id, want.NodeCount))
	}
	// Local: the provider's reading of the operation it waited for.
	diags.AddError("The scale was cancelled",
		redactDiagnosticText(fmt.Sprintf("The platform stopped the scale (`%s`) before it changed the cluster: its "+
			"operation reads `cancelled`, and cluster `%s` is `%s` and still has %s. Someone else cancelled it, "+
			"with the `%s` action, the console or the API, since the provider never cancels a scale it waits "+
			"for. Nothing else was undone. State keeps the counts the cluster has. The next plan asks for the "+
			"scale again, and applying it scales the cluster.", now.execution, after.Id, now.state,
			strings.Join(pools, ", "), ResourceName(clusterCancelOperationActionSuffix))))
}

func (r *clusterResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State)
	var state clusterModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	target, ok := resolveScope(r.meta, state.Region, state.Project, &resp.Diagnostics)
	if !ok {
		return
	}
	ctx, cancel := withTimeout(ctx, state.Timeouts.Delete, clusterStates.timeout(r.meta.Wait), &resp.Diagnostics)
	defer cancel()
	if resp.Diagnostics.HasError() {
		return
	}
	h := heldCluster{r.meta.Client, target, state.ID.ValueString(), heldUID(ctx, req.Private)}
	record := loadCreateRecord(ctx, req.Private, h.uid)
	if !r.startDelete(ctx, h, destroyBusyOf(state.OnDestroyBusy), record.recoversUnattended(state.OnCreateTimeout), record, &resp.Diagnostics) {
		return
	}

	if err := r.waitForDeleted(ctx, h); !errors.Is(err, errHeldClusterGone) {
		clusterStates.reportDeleteWait(&resp.Diagnostics, err)
	}
}

// ImportState preserves both scripted import forms: a bare id or `region/project/id`.
func (r *clusterResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	importScoped(ctx, r.meta, importForm{
		resource: ResourceName(clusterResourceSuffix),
		key:      "id",
	}, req, resp)
}

// IdentitySchema is what an import block's `identity` takes.
func (r *clusterResource) IdentitySchema(_ context.Context, _ resource.IdentitySchemaRequest, resp *resource.IdentitySchemaResponse) {
	resp.IdentitySchema = scopedIdentitySchema("id", "")
}

func (r *clusterResource) projectAnswer(ctx context.Context, target clusterTarget, a clusterAnswer, prior clusterModel, phase string, action apiCall) (clusterModel, bool, diag.Diagnostics) {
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
	got, diags := r.model(ctx, target, *a.cluster, prior)
	return got, true, diags
}

func (r *clusterResource) model(ctx context.Context, target clusterTarget, c k0rdent.Cluster, prior clusterModel) (clusterModel, diag.Diagnostics) {
	out, diags := clusterStateFrom(ctx, c, prior, r.meta.defaultTags())
	// A ClusterType version is a snapshot that doesn't change, so a cluster
	// still bound to the one prior recorded keeps the Kubernetes version
	// recorded with it, and only a new binding asks again.
	if resolved := out.ClusterTypeResolved.ValueString(); resolved != "" &&
		prior.ClusterTypeResolved.ValueString() == resolved && !prior.KubernetesVersion.IsUnknown() && !prior.KubernetesVersion.IsNull() {
		out.KubernetesVersion = prior.KubernetesVersion
	} else {
		out.KubernetesVersion = boundKubernetesVersion(ctx, r.meta, target.region, resolved, &diags)
	}
	out.failed.Reason, out.failed.Detail = reasonString(c.StateReason), clusterStates.detail(c)
	out.VPC = types.StringNull()
	if c.Uid != nil {
		uid := c.Uid.String()
		out.uid = uid
		var d diag.Diagnostics
		out.VPC, d = ownedVPC(ctx, r.meta, target, k0rdent.ListVPCsParams{ClusterId: &uid})
		diags.Append(d...)
	}
	if !diags.HasError() {
		out.VPC = holdVPCThroughTeardown(r.meta, target, releasedInputs(clusterStates, c), out.VPC, prior.VPC)
	}
	return out, diags
}

// The generated client silently accepts nil for required read-only properties.
func clusterStateFrom(ctx context.Context, c k0rdent.Cluster, prior clusterModel, defaults defaultTags) (clusterModel, diag.Diagnostics) {
	// The create token is the provider's, not the user's, so it never shows.
	tags, diags := tagAnswerOfRequired(c.Tags).forResource(prior.Tags)
	md := prior.metadata().read(metadataAnswer{DisplayName: c.DisplayName, Description: c.Description, Tags: tags, Defaults: defaults})

	out := clusterModel{
		OnDestroyBusy:   prior.OnDestroyBusy,
		OnFailed:        prior.OnFailed,
		OnCreateTimeout: prior.OnCreateTimeout,

		ID: types.StringValue(c.Id),
		// From prior state: the response does not echo them.
		Region:    prior.Region,
		Timeouts:  prior.Timeouts,
		SSHAccess: clusterSSHAccessState(prior.SSHAccess),
		// Write-only: never held in state.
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
		APIEndpoint:     apiEndpointOf(c),
		State:           types.StringNull(),
		NodeCount:       types.Int64Null(),

		createToken: createTokenOf(presentMap(c.Tags)),
	}
	if c.State != nil {
		out.State = types.StringValue(string(*c.State))
	}

	// `clusterType` is where the round trip is genuinely undefined, so the
	// configured value is kept when the returned one is the same binding under
	// either documented reading, and what the platform said is recorded.
	returned := ""
	if c.ClusterType != nil {
		returned = *c.ClusterType
	}
	out.ClusterTypeResolved = types.StringValue(returned)
	configured := prior.ClusterType.ValueString()
	switch {
	case configured == "":
		// Import: there is nothing to preserve, so the platform's value is the
		// configuration. A plan straight after import will say whether it
		// matches the `.tf` the user wrote.
		out.ClusterType = types.StringValue(returned)
	case returned == "":
		// The contract marks `clusterType` required, and describes it as
		// "Omitted for pre-cutover clusters that predate the ClusterType
		// binding" in the same breath. Keep the configured value rather than
		// null a required argument out of state on a cluster that is otherwise
		// fine.
		out.ClusterType = prior.ClusterType
		diags.AddWarning(
			"The cluster did not report a cluster type",
			fmt.Sprintf("`getCluster` returned no `clusterType` for %q. The configured value is kept "+
				"in state. The contract marks the field required and also describes it as omitted "+
				"for clusters that predate the ClusterType binding, so this may be either.", c.Id),
		)
	case clusterTypeRefEquivalent(configured, returned) != refMismatch:
		out.ClusterType = prior.ClusterType
	default:
		// A real difference. Write what the platform says and let Terraform propose
		// the replacement, since `cluster_type` is immutable and the cluster is
		// bound to something else.
		out.ClusterType = types.StringValue(returned)
	}

	// The platform returns every pool the cluster has and the model holds the
	// sparse set this configuration manages, so narrow the read to the keys already
	// known: a pool nobody asked about would otherwise appear in state and look
	// like something to remove. With nothing known, as on an import, take them all.
	settled := map[string]int64{}
	total := int64(0)
	for _, p := range c.NodePools {
		settled[p.Id] = int64(p.NodeCount)
		total += int64(p.NodeCount)
	}
	if c.NodeCount != nil {
		out.NodeCount = types.Int64Value(int64(*c.NodeCount))
	} else {
		// Optional and read-only; derive it rather than leave a null where a
		// number obviously belongs.
		out.NodeCount = types.Int64Value(total)
	}

	keep := settled
	if !prior.NodePool.IsNull() && !prior.NodePool.IsUnknown() {
		known, d := clusterPoolsFromModel(ctx, prior.NodePool)
		diags.Append(d...)
		keep = map[string]int64{}
		for id := range known {
			if count, ok := settled[id]; ok {
				keep[id] = count
			} else {
				// The configuration names a pool the cluster does not have. Keep it
				// visible so the plan proposes it rather than silently dropping it: the
				// API answers 422 for an unknown pool id, and that error is more use
				// than a vanishing attribute.
				keep[id] = int64(known[id])
				diags.AddWarning(
					"A configured node pool is not on the cluster",
					fmt.Sprintf("`node_pool[%q]` is in the configuration for %q but the platform "+
						"reports no pool with that id. Pool ids come from the bound ClusterType "+
						"version.", id, c.Id),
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

	// Security groups, always as the platform reports them and in its order. The
	// field is required and `[]` when none, and an omission reads the same way, so
	// the attribute is never null after a read and a configured `[]` matches a
	// cluster with no groups.
	groups := c.SecurityGroups
	if groups == nil {
		groups = []string{}
	}
	sg, d := types.ListValueFrom(ctx, types.StringType, groups)
	diags.Append(d...)
	out.SecurityGroups = sg
	out.StorageCeilingGiB = storageCeilingFrom(c)

	return out, diags
}

// waitForCluster blocks until the cluster leaves its transient states. A wait
// that ends with the cluster read `failed` says why as far as the platform's
// runtime event log does: see explainFailure.
func (r *clusterResource) waitForCluster(ctx context.Context, h heldCluster, what string, read stateRead[k0rdent.Cluster]) error {
	events := &eventFollower{r: r, target: h.target, id: h.id}
	var failed bool
	var execution, reason string
	err := clusterStates.awaitSettled(ctx, r.meta.Wait, what, func(ctx context.Context) (*k0rdent.Cluster, *http.Response, []byte, error) {
		body, resp, raw, err := read(ctx)
		if body != nil {
			failed = body.State != nil && *body.State == k0rdent.ClusterStateFailed
			execution, reason = executionOf(body), reasonString(body.StateReason)
		}
		events.poll(ctx)
		return body, resp, raw, err
	})
	err = r.explainWait(ctx, h.target, h.id, err, failed, execution, events)
	if failed && (refusedByPlatform(err) || failedWhenStopped(err)) {
		return failedClusterWait{error: err, reason: reason}
	}
	return err
}

var errHeldClusterGone = errors.New("the held cluster is gone")

func (r *clusterResource) waitForDeleted(ctx context.Context, h heldCluster) error {
	events := &eventFollower{r: r, target: h.target, id: h.id}
	var failed bool
	var execution string
	err := clusterStates.awaitDeleted(ctx, r.meta.Wait, "the cluster to finish deleting", func(ctx context.Context) (*k0rdent.Cluster, *http.Response, []byte, error) {
		a := h.get(ctx)
		switch a.kind {
		case clusterAnother:
			return nil, a.response, a.raw, errHeldClusterGone
		case clusterNoUID:
			return nil, a.response, a.raw, errors.New("the cluster delete read returned no UID, so the recorded UID can't be confirmed")
		case clusterSame, clusterUnbound:
			failed = a.cluster.State != nil && *a.cluster.State == k0rdent.ClusterStateFailed
			execution = executionOf(a.cluster)
		}
		events.poll(ctx)
		return a.cluster, a.response, a.raw, a.transport
	})
	return r.explainWait(ctx, h.target, h.id, err, failed, execution, events)
}

// explainWait adds what the platform can say about a wait that didn't end well:
// the event log's warnings and errors for a `failed` cluster, its last line for a
// timeout, and the operation's execution id either way.
func (r *clusterResource) explainWait(ctx context.Context, target clusterTarget, id string, err error, failed bool, execution string, events *eventFollower) error {
	switch {
	case err == nil:
		return nil
	case failed:
		err = r.explainFailure(ctx, target, id, err)
	case errors.Is(err, errWaitTimeout):
		err = events.explainTimeout(err)
	default:
		return err
	}
	return namesExecution(err, execution)
}

func executionOf(c *k0rdent.Cluster) string {
	if c.Operation == nil || c.Operation.ExecutionId == nil {
		return ""
	}
	return *c.Operation.ExecutionId
}

// securityGroupsChanged reports whether the plan asks for a different binding. An
// unknown plan value is the attribute left out with nothing in state yet.
func securityGroupsChanged(plan, state clusterModel) bool {
	if plan.SecurityGroups.IsNull() || plan.SecurityGroups.IsUnknown() {
		return false
	}
	return !plan.SecurityGroups.Equal(state.SecurityGroups)
}

// setSecurityGroups replaces the cluster's whole binding and waits for the
// cluster to settle. The platform answers 202 and re-renders every network
// bundle the cluster has, which moves it to `updating` until that finishes.
func (r *clusterResource) setSecurityGroups(ctx context.Context, h heldCluster, list types.List) diag.Diagnostics {
	var diags diag.Diagnostics
	groups, d := optionalStringList(ctx, list)
	diags.Append(d...)
	if diags.HasError() || groups == nil {
		return diags
	}

	updated, err := r.meta.Client.UpdateClusterWithResponse(ctx, h.target.region, h.target.project, h.id,
		k0rdent.ClusterUpdateRequest{SecurityGroups: groups})
	if err != nil || (updated.JSON200 == nil && updated.JSON202 == nil) {
		httpResp, respBody := updated.HTTPResult()
		addAPIError(&diags, "change the cluster's security groups", httpResp, respBody, err)
		return diags
	}
	noteSent(ctx, "security group update")
	if err := r.waitForCluster(ctx, h, "the cluster to apply its security groups", h.reader("security group poll")); err != nil {
		addClusterWaitError(&diags, "The cluster did not settle after its security groups changed",
			changeKeepsRunning, err)
	}
	return diags
}

func clusterPoolsFromModel(ctx context.Context, m types.Map) (map[string]int, diag.Diagnostics) {
	var diags diag.Diagnostics
	out := map[string]int{}
	if m.IsNull() || m.IsUnknown() {
		return out, diags
	}
	var pools map[string]clusterNodePoolModel
	diags.Append(m.ElementsAs(ctx, &pools, false)...)
	for id, p := range pools {
		if p.NodeCount.IsNull() || p.NodeCount.IsUnknown() {
			continue
		}
		out[id] = int(p.NodeCount.ValueInt64())
	}
	return out, diags
}

// refuseExisting is createGuard for a cluster. One carrying this provider's
// create token warns for replacement handling, since a Terraform apply made it
// and a tainted plan to replace it is also the plan a destroy refreshes with. An
// untagged row matching a dropped object warns too. Any other untagged row gets
// the durable-token mismatch refusal when configuration supplies a token, or the
// ownership refusal otherwise.
func (r *clusterResource) refuseExisting(ctx context.Context, plan tfsdk.Plan, config tfsdk.Config, diags *diag.Diagnostics) {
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
	found.busyNote = " With `on_destroy_busy = \"wait\"`, it waits for the operation to finish instead of " +
		"cancelling it."
	r.reportExistingCreate(ctx, plan, diags, found, a, configuredToken, adoptOnly)
}

func (r *clusterResource) reportExistingCreate(ctx context.Context, plan tfsdk.Plan, diags *diag.Diagnostics,
	found existing, a clusterAnswer, configuredToken types.String, adoptOnly types.Bool) {
	id, token := found.id, createTokenOf(presentMap(a.cluster.Tags))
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

// onlyProviderSettingsChanged says an update changes nothing the platform holds.
// The metadata fields are the caller's to compare, since it already has.
func onlyProviderSettingsChanged(plan, state clusterModel) bool {
	change, _ := classifyRefChange(plan.ClusterType.ValueString(), boundRef(state),
		k0rdent.ClusterState(state.State.ValueString()))
	return change == refUnchanged && plan.NodePool.Equal(state.NodePool) &&
		!securityGroupsChanged(plan, state) && !storageRaised(plan, state)
}

// clusterCreateInputs are what a create plan compares with the cluster it
// would adopt. The rest are unknown in the plan, or the create records them
// from the plan.
func clusterCreateInputs() []string {
	return []string{
		nameClusterType, nameDescription, nameDisplayName, nameNodePool, nameSecurityGroups,
		nameSSHAccess, nameStorageCeilingGiB, "tags", tagsAllAttribute,
	}
}

// checkAdoptCreatePlan refuses an adopt-only plan without prior state whose
// planned inputs differ from what the create readback records for the
// token-matched cluster the plan read.
func (r *clusterResource) checkAdoptCreatePlan(ctx context.Context, found adoptedCreate, plan tfsdk.Plan, diags *diag.Diagnostics) {
	if recorded, ok := r.adoptedCreateState(ctx, found, plan, true, diags); ok {
		newCreateDrift(nameCluster, true, plan).compare(diags, plan.Raw, recorded, clusterCreateInputs())
	}
}

// warnPlainCreateDrift warns when a plain create plan without prior state
// differs from the token-matched cluster the plan read. Its apply would adopt
// that cluster and refuse to record it. This plan can't tell a lost-state
// retry from a tainted row's replacement, so it only warns. It skips the SSH
// access read, which the plan doesn't otherwise send, so it doesn't compare
// `ssh_access`. The apply still does.
func (r *clusterResource) warnPlainCreateDrift(ctx context.Context, found adoptedCreate, plan tfsdk.Plan, diags *diag.Diagnostics) {
	var unread diag.Diagnostics
	recorded, ok := r.adoptedCreateState(ctx, found, plan, false, &unread)
	if !ok || unread.HasError() {
		return
	}
	drift := newCreateDrift(nameCluster, false, plan)
	drift.planWarning = true
	drift.compare(diags, plan.Raw, recorded, slices.DeleteFunc(clusterCreateInputs(), func(name string) bool { return name == nameSSHAccess }))
}

// adoptedCreateState is the state the create readback would record for the
// token-matched cluster the plan read. readSSH reads its SSH access too.
func (r *clusterResource) adoptedCreateState(ctx context.Context, found adoptedCreate, plan tfsdk.Plan, readSSH bool, diags *diag.Diagnostics) (tftypes.Value, bool) {
	var planned clusterModel
	if d := plan.Get(ctx, &planned); d.HasError() {
		diags.Append(d...)
		return tftypes.Value{}, false
	}
	// The projection the create readback applies. Its warnings repeat at apply.
	got, d := clusterStateFrom(ctx, found.cluster, planned, r.meta.defaultTags())
	if d.HasError() {
		refuseUnverifiedAdoptCreate(diags, fmt.Sprintf("The plan couldn't project cluster %q: %s.", found.id, d.Errors()[0].Summary()))
		return tftypes.Value{}, false
	}
	if readSSH {
		// A failed read leaves the planned value, as the readback does when its read fails.
		users, reported, _ := r.readSSHAccess(ctx, found.target, found.id, planned.SSHAccess)
		if reported && (!noSSHUsers(users) || noSSHUsers(got.SSHAccess)) {
			got.SSHAccess = users
		}
	}
	got.SSHAccess = sshAccessWithoutUnknownCredentials(ctx, got.SSHAccess, &d)
	recorded := tfsdk.State{Schema: plan.Schema, Raw: tftypes.NewValue(plan.Raw.Type(), nil)}
	if d := recorded.Set(ctx, &got); d.HasError() {
		diags.Append(d...)
		return tftypes.Value{}, false
	}
	return recorded.Raw, true
}
