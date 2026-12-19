package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/listvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/setvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/listplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/mapplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/setplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func (r *clusterResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Version: stateHistories[clusterResourceSuffix].version(),
		MarkdownDescription: "A Kubernetes cluster, created from a ClusterType in a project.\n\nRequires `region` and " +
			"`project`, on the provider block or on this resource. Create, scale and destroy run " +
			"asynchronously. The resource waits for each to settle, up to its " +
			"`timeouts` block. Create and delete default to `" +
			shortDuration(DefaultLongOperationTimeout) +
			"`, the rest to the provider's `operation_timeout`.\n\n" +
			"A timeout or interruption stops the wait. The operation can keep running. " +
			"An interrupted wait for an accepted create with a verified UID keeps the row untainted by default. The next apply waits for the same cluster. " +
			"A timeout taints a retained create row by default. Verify its UID before running `terraform untaint <address>` to keep it. " +
			"For an accepted create with a verified UID, `on_create_timeout = \"keep\"` preserves the row without taint after a timeout too. An unsettled claim leaves no new row before transfer. A later refusal can retain the UID and proposed receipt. Retry with the original token after settlement. " +
			"Apply waits for an unfinished create when the plan schedules recovery. A refresh reporting `failed` follows `on_failed`. An unsuccessful GET cannot confirm failure. " +
			"Use an active-state postcondition to require readiness.\n\n" +
			"A token cannot prove the original UID after state loss. Anyone with tag access can copy it. " +
			"Adoption checks the scope, token and returned UID. Without a held row, `adopt_only` requires explicit import. Check for another owner first. A regular claim also checks settings and transfers the receipt before success. " +
			"A mismatch can require import. Without a durable token, a new random token can also fail proof and produce import advice. " +
			"Check the replacement order before approval. A destroy-first replacement can delete the cluster and its workloads. " +
			"A create-before-destroy replacement can claim the cluster or fail before deletion. " +
			"A destroy that stops waiting leaves the cluster in state. After an accepted delete, the next `terraform destroy` waits for the same delete. A busy wait can expire before acceptance. " +
			"A killed run can leave a cluster building without a state row. Check the platform before retrying. " +
			"With the same durable `create_token` on the next apply, the provider checks the cluster again and can still refuse it.\n\nA failed create retained with [`on_create_timeout = " +
			"\"keep\"`](#optional) is an exception to the provider's replacement guard. It can plan " +
			"replacement without `allow_replace` when the failure policy allows it. The original non-cancelled execution, UID, completion time and failed state must still match. Terraform's own `-replace` and taint-driven replacement are outside that " +
			"guard.\n\nThe platform deletes a cluster once its operation stops. If the cluster is `creating` " +
			"or `updating`, destroy can request cancellation by default or wait under `on_destroy_busy`. The operation can finish before cancellation, and either path can time out. If the last refresh saw an operation, a plan that destroys the cluster " +
			"warns before approval. So does a plan that replaces an untainted cluster. Cancellation stops " +
			"the operation. A cancelled upgrade leaves the cluster `failed`. A plan that replaces a tainted cluster warns from the " +
			"platform's read, since Terraform doesn't show the provider the tainted one. Only destroy requests cancellation automatically. This includes the destroy in a replacement. Set " +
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
			"create_receipt_digest": computedResourceString("Digest of the cluster's create receipt. Terraform retains this computed value " +
				"so replacement can verify ownership before deleting the recorded cluster."),
			nameClusterType: schema.StringAttribute{
				Required: true,
				MarkdownDescription: "Reference to the ClusterType to create this cluster from, as returned in a cluster type's " +
					"`self_link`, for example `" +
					exampleClusterTypeRef +
					"`. The `/versions/{id}` segment is optional: omit it to bind the ClusterType's current " +
					"version, include it to pin one. Both a path and an absolute URL are accepted. Changing it to " +
					"another ClusterType replaces the cluster.\n\nCheck that your deployment supports `upgradeCluster`. API 1.3.1 " +
					"declares the operation ahead of implementation. See [ClusterType upgrades](../guides/cluster-type-upgrades.md) for deployment requirements. " +
					"If your deployment supports it, pin a later `available` version of the same " +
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
			"cluster_type_resolved": computedStringUseStateForUnknown("The `clusterType` value the platform returned, verbatim. The platform's value can differ from " +
				"`cluster_type`. It can resolve an unversioned reference to a pinned `/versions/{id}` reference " +
				"or return a path for an absolute URL. This attribute exists so that resolution is visible in " +
				"state rather than hidden by the provider's comparison."),
			nameKubernetesVersion: computedStringUseStateForUnknown("The Kubernetes version the bound ClusterType version carries, such as `v1.35.1+k0s.0`, read " +
				"from that version's `k8s.k0sVersion`. The Kubernetes version is read only. The platform " +
				"chooses it from the ClusterType version. Change it by pinning `cluster_type` to a later " +
				"version. A plan that upgrades shows the version the upgrade reaches. This is the bound " +
				"version. During an upgrade, the `" +
				ResourceName(clusterDataSourceSuffix) +
				"` data source's `control_plane_version` reports what the control plane currently runs. Null " +
				"when the bound version carries no Kubernetes configuration, or the platform no longer finds it."),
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
				Validators: tagValidators(),
			},
			tagsAllAttribute: tagsAllSchemaAttribute(""),
			nameNodePool: schema.MapNestedAttribute{
				Optional:      true,
				Computed:      true,
				PlanModifiers: []planmodifier.Map{mapplanmodifier.UseStateForUnknown()},
				MarkdownDescription: "Node counts keyed by pool ID. Supply a count for every pool whose `node_count_default` is null. " +
					"For other pools, omit the key to use the ClusterType default at creation. Terraform checks for count drift only on pools you name.\n\n" +
					"Changing a worker count requests an in-place resize. Control-plane pools cannot scale. " +
					"See [Known platform limitations](#known-platform-limitations) before resizing an empty pool." +
					knownGap("The platform exposes the machine type by name only. "+
						"To choose a pool for its hardware, write the pool ID as a literal."),
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						nameNodeCount: schema.Int64Attribute{
							Required: true,
							MarkdownDescription: "Number of nodes in this pool. Must lie within the ClusterType " +
								"pool's `node_count_min` and `node_count_max` where those are set. The plan checks known counts " +
								"on creation and when a pool count changes.",
							Validators: []validator.Int64{int64validator.AtLeast(0)},
						},
						nameLabels: schema.MapAttribute{
							Computed:      true,
							ElementType:   types.StringType,
							PlanModifiers: []planmodifier.Map{mapplanmodifier.UseNonNullStateForUnknown()},
							MarkdownDescription: "Read-only Kubernetes labels reported for this worker pool. " +
								"Null when the pool has no labels. " +
								"If the platform omits a pool from your configuration in its response, the provider keeps the last known value. Without a prior value, this attribute is null. " +
								"Labels require a ClusterTemplate built with the `cluster-nico` chart 0.11.2 or later.",
						},
						nameTaints: schema.ListNestedAttribute{
							Computed:      true,
							PlanModifiers: []planmodifier.List{listplanmodifier.UseNonNullStateForUnknown()},
							MarkdownDescription: "Read-only Kubernetes taints reported for this worker pool. " +
								"Null when the pool has no taints. " +
								"If the platform omits a pool from your configuration in its response, the provider keeps the last known value. Without a prior value, this attribute is null.",
							NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
								nameTaintKey:   computedResourceString("Kubernetes taint key reported for this pool."),
								nameTaintValue: computedResourceString("Value associated with the taint key. Null when the taint has no value."),
								nameTaintEffect: computedResourceString("What happens to pods that don't tolerate this taint: " +
									"`NoSchedule`, `PreferNoSchedule` or `NoExecute`."),
							}},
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
			nameState: computedStringUseStateForUnknown("Lifecycle state as last read. This resource waits for a settled state, so it is normally " +
				"`active`. If the platform reports `failed`, the plan warns with the platform's reason. It " +
				"plans an update that waits for recovery unless `on_failed` is `keep` or a cancelled operation " +
				"left it `failed`. A failed create retained " +
				"with [`on_create_timeout = \"keep\"`](#optional) is an exception to the provider's " +
				"replacement guard. It can plan replacement without `allow_replace` when the failure policy allows it. The original non-cancelled execution, UID, completion time and failed state must still match."),
			nameSelfLink: computedStringUseStateForUnknown("Platform-defined reference to this cluster."),
			nameAPIEndpoint: schema.StringAttribute{
				Computed: true,
				MarkdownDescription: apiEndpointDescription() +
					" Refresh reads the URL from the platform. A URL that arrives after create or changes later " +
					"updates state without planning a cluster change.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseNonNullStateForUnknown()},
			},
			nameClusterCACertificate: schema.StringAttribute{
				Computed: true,
				MarkdownDescription: clusterCACertificateDescription() +
					" Refresh reads the bundle from the platform. A bundle that arrives after create or changes later " +
					"updates state without planning a cluster change.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseNonNullStateForUnknown(),
					hostedClusterCAPlanModifier{},
				},
			},
			"vpc": computedStringUseStateForUnknown("Id of the VPC this cluster brought with it. Name the VPC through this attribute. " +
				"When a new cluster with `adopt_only = false` reaches `active`, the provider waits for the platform to list the VPC. " +
				"It waits up to 2 minutes, within the create timeout. If it still isn't listed, the apply keeps the cluster " +
				"with this attribute null and warns. " +
				"If you rerun `terraform apply` after an interrupted create and the cluster is already `active`, the provider can skip the wait. " +
				"In that case, `vpc` can stay null without a warning. A later refresh reads the ID once the API lists the VPC. " +
				"A data source can leave the ID unknown at plan time. This attribute stays known during an update, " +
				"so dependent peerings and security group bindings avoid replacement. A peering takes it as " +
				"`vpc`, and a peering in this project that points at it takes it " +
				"as `remote_vpc`."),
			nameSecurityGroups: clusterSecurityGroupsAttribute(),
			nameStorageCeiling: storageCeilingAttribute(),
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
					"users on such a cluster's nodes, set `allow_replace = true`, run `terraform apply -replace=<address>`, " +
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
	declareReplacementGuard(&resp.Schema, clusterTenantState, &resp.Diagnostics)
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
