package provider

import (
	"context"
	"fmt"
	"math"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/mapvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/setvalidator"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/mapplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/setplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func (r *instanceGroupResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Version: stateHistories[instanceGroupResourceSuffix].version(),
		MarkdownDescription: "A group of bare hosts provisioned from a ClusterType's node pools, without a " +
			"Kubernetes control plane.\n\nSet `region` and `project` in the provider configuration " +
			"or on this resource.\n\n" +
			"If a replacement finishes after the runner stops, run a fresh plan. " +
			"If the UID at the same ID changed, the platform has a different group. " +
			"When the lookup finds a live group, the create plan shows the `adopt_uid` line that takes it over. " +
			"A failed lookup or a group that disappeared produces no warning. " +
			"Check ownership before you add it. If another configuration manages the group, choose a different ID.",
		Blocks: map[string]schema.Block{
			nameTimeouts: hardwareTimeouts(ctx),
		},
		Attributes: map[string]schema.Attribute{
			nameRegion:               regionAttribute(),
			nameProject:              projectAttribute(),
			onCreateTimeoutAttribute: onCreateTimeoutSchemaAttributeFor("instance group"),
			adoptUIDAttribute:        adoptUIDSchemaAttribute(instanceGroupKind, false),
			"id":                     hardwareIDAttribute("Instance group"),
			"uid":                    uidAttribute(instanceGroupKind),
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
			"cluster_type_resolved": computedStringUseStateForUnknown("The `clusterType` value the platform returned, verbatim. " +
				"It can be a relative path or an absolute URI, so it can differ in form from " +
				"`cluster_type` while naming the same version."),
			nameDisplayName: metadataStringAttribute("Human-friendly name. One of only two mutable fields on this resource."),
			nameDescription: metadataStringAttribute("Free-form description. The other mutable field."),
			nameGroupReleaseInstances: schema.MapAttribute{
				Optional:    true,
				ElementType: types.SetType{ElemType: types.StringType},
				MarkdownDescription: "Instance IDs to release in place, keyed by node pool ID. Lower each affected pool's " +
					"`node_pool` size in the same plan by the number of named hosts still present. " +
					"The IDs must be known at plan time. The plan lists the exact releases and ignores IDs that already left the group. " +
					"Deprovision the selected hosts before applying, with the platform API's instance group `deprovision` operation. " +
					"The provider has no operation for that. " +
					"If a release fails, apply again. The plan names the hosts the group still holds. " +
					"If an apply ends without an answer to a release, apply the same names again before naming other hosts. " +
					"The first request can still arrive and release its hosts too. " +
					"A decrease that names no remaining hosts requires guarded replacement.",
			},
			nameNodePool: schema.MapNestedAttribute{
				Optional: true,
				Computed: true,
				MarkdownDescription: "Host counts per pool, keyed by the ClusterType node pool's id.\n\nAs on a cluster, this is a " +
					"**sparse override set**, not the full pool list. The platform creates every pool on the bound " +
					"ClusterType version. Omit a pool to use its default size. Supply a size for every pool whose " +
					"`node_count_default` is null. Only the " +
					"pools named here are in state and drift-checked. The `" +
					ResourceName(instanceGroupDataSourceSuffix) +
					"` data source's `node_pools` lists them all.\n\nGrowing a pool scales in place. A count-only decrease " +
					"requires guarded replacement because the API's scale-down request needs specific instance IDs. " +
					"Set `release_instances` on this resource to " +
					"release specific deprovisioned hosts in place. " +
					"The plan compares a newly listed " +
					"pool with its size on the platform. An unchanged size sends nothing. A larger size scales the " +
					"pool, and a smaller size requires a named shrink or replacement. The plan warns about a pool the group doesn't have, and the apply refuses it. " +
					"Create a pool at a positive size if you expect to grow it. A pool created at zero has no " +
					"reservation to extend. The API can reserve hosts again after a pool has been drained, " +
					"except when the group counts against organization limits. " +
					"Removing a pool from this map stops managing it and leaves it on the group. An import reads " +
					"every pool, so a configuration that names fewer plans an update that drops the rest from " +
					"state.\n\nA scale waits, within the `update` timeout, while another operation on the group " +
					"finishes or its quota accounting settles. The platform can't scale a pool when its desired " +
					"size differs from the hosts it holds. If a scale adds only some of its hosts, apply again. The " +
					"provider sets the desired size to the number held, which provisions nothing, then grows from there. To keep the " +
					"hosts already held, set the size to that number." +
					knownGap("The platform exposes the machine type by name only. "+
						"To choose a pool for its hardware, write the pool ID as a literal."),
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						"size": schema.Int64Attribute{
							Required: true,
							MarkdownDescription: "Number of hosts to provision in this pool. The plan checks known sizes " +
								"against the ClusterType pool's bounds on creation and when a pool size changes.",
							Validators: []validator.Int64{int64validator.Between(0, math.MaxInt32)},
						},
					},
				},
				Validators: []validator.Map{
					describedMap{mapvalidator.SizeAtLeast(1), "must name at least one pool"},
					poolKeys(),
				},
				PlanModifiers: []planmodifier.Map{
					instanceGroupPoolPlan{Map: mapplanmodifier.UseStateForUnknown()},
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
			nameState:           computedResourceString(descLifecycleState),
			nameSelfLink:        computedStringUseStateForUnknown("Platform-defined reference to this instance group."),
			"vpc": computedStringUseStateForUnknown("The ID of the VPC the platform created for this instance group. " +
				"If the cluster type declares VPCs, the provider waits for the VPC to appear after the group becomes `active`. " +
				"It waits up to two minutes within the create timeout. If the VPC is still missing, the provider warns and saves `null`. " +
				"A later apply reads the ID once the API lists the VPC. " +
				"When you resume an unfinished create, Terraform may not know the VPC ID until apply. " +
				"Use a fixed `for_each` key and pass the ID as a value. " +
				"For a peering, use `vpc` for the local VPC and `remote_vpc` for the peer."),
		},
	}
	declareReplacementGuard(&resp.Schema, instanceGroupTenantState, &resp.Diagnostics)
}
