package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/boolplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/listplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/objectplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func (r *networkResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Version: stateHistories[networkResourceSuffix].version(),
		MarkdownDescription: "A tenant fabric network: an Ethernet (EVPN), InfiniBand or NVLink segment that subnets are " +
			"allocated inside.\n\nExactly one of `evpn`, `infiniband` or `nvlink` must be set, and it is the " +
			"one that decides the network's `type`. You can change `display_name`, `description` and `tags` " +
			"in place. Other changes replace the network because the API can't update a fabric.\n\nNetworks " +
			"created by a cluster are not managed here. They carry a `cluster_id`, and the tenant API " +
			"answers `409` to any write against them.\n\nRequires `region` and `project` on the provider.",
		Blocks: map[string]schema.Block{
			nameTimeouts: timeouts.Block(ctx, timeouts.Opts{
				Create: true, Update: true, Delete: true,
			}),
		},
		Attributes: map[string]schema.Attribute{
			nameRegion:  regionAttribute(),
			nameProject: projectAttribute(),
			createTokenAttribute: schema.StringAttribute{
				Optional:  true,
				WriteOnly: true,
				Validators: []validator.String{createTokenNonBlankValidator(),
					stringvalidator.AlsoRequires(path.MatchRoot("id"))},
				MarkdownDescription: "A durable token for recovering an interrupted network create. Set `id` and supply the same " +
					"token before the first apply and on every retry. If Terraform loses state after a network " +
					"create, the next apply looks up its `id`, `region` and `project`. It adopts the network only " +
					"when the token matches and the platform reports the UID. Use a different token for each " +
					"intended network. Terraform keeps this value out of plan and state. Use an ephemeral input " +
					"variable when applying a saved plan. The platform stores the value in its create-token tag and " +
					"returns it on reads. It is used on create and recovery. Updates preserve the existing tag.",
			},
			"id": generatedIDAttribute("Network name, and the id this resource is imported by. Omit it to generate an ID from `tf-` " +
				"and 16 hex digits. The provider can use that ID to look up a create whose reply was lost. " +
				"Cannot be changed after creation."),
			nameDisplayName: schema.StringAttribute{
				Optional:            true,
				MarkdownDescription: "Human-friendly name. One of three mutable fields.",
			},
			nameDescription: schema.StringAttribute{
				Optional:            true,
				MarkdownDescription: descFreeForm,
			},
			"tags": schema.MapAttribute{
				Optional:    true,
				ElementType: types.StringType,
				MarkdownDescription: "User-defined labels. The platform keeps `systemTags` separately. The resource doesn't expose " +
					"them, so platform writes can't conflict with configured tags.",
				Validators: []validator.Map{reservedTags},
			},
			tagsAllAttribute: tagsAllSchemaAttribute(""),

			"evpn": schema.SingleNestedAttribute{
				Optional:            true,
				MarkdownDescription: "An Ethernet fabric network. Sets `type` to `evpn`.",
				PlanModifiers: []planmodifier.Object{objectplanmodifier.RequiresReplaceIf(evpnRequiresReplace,
					"Replaces the network unless the only difference is a `vlan_id` the allocated id satisfies.",
					"Replaces the network unless the only difference is a `vlan_id` the allocated id satisfies.")},
				Attributes: map[string]schema.Attribute{
					"service_type": schema.StringAttribute{
						Required:            true,
						MarkdownDescription: "`l2vpn` for an L2 EVPN fabric, `l3vpn` for an L3 one.",
						Validators:          []validator.String{oneOfEnum(k0rdent.NetworkCreateRequestEVPNEvpnTypeValues())},
					},
					"mtu": schema.Int64Attribute{
						Optional:            true,
						Computed:            true,
						MarkdownDescription: "Maximum transmission unit. The platform applies its own when unset.",
						PlanModifiers:       []planmodifier.Int64{int64planmodifier.UseStateForUnknown()},
						Validators: []validator.Int64{int64validator.Between(
							k0rdent.NetworkCreateRequestEVPNMtuMinimum, k0rdent.NetworkCreateRequestEVPNMtuMaximum)},
					},
					"dhcp_enabled": schema.BoolAttribute{
						Optional: true,
						Computed: true,
						Default:  booldefault.StaticBool(false),
						MarkdownDescription: "Whether DHCP serves addresses on this network. When the platform " +
							"reports no value, as for a network created without one, state holds `false`, the " +
							"fabric's default.",
						PlanModifiers: []planmodifier.Bool{boolplanmodifier.UseStateForUnknown()},
					},
					"dns_servers": schema.ListAttribute{
						Optional:    true,
						Computed:    true,
						ElementType: types.StringType,
						MarkdownDescription: "Resolver addresses, in order. A List rather than a Set " +
							"because resolver order is significant.",
						PlanModifiers: []planmodifier.List{listplanmodifier.UseStateForUnknown()},
					},
					"vlan_id": schema.StringAttribute{
						Optional: true,
						Computed: true,
						MarkdownDescription: "VLAN id as a string, e.g. `\"100\"`, or `\"auto\"` to let " +
							"the platform allocate one. The API doesn't report the id it allocates.",
						PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown(), autoKeepsAllocated{"Keeps the allocated VLAN id in state when configuration asks for \"auto\"."}},
						Validators:    []validator.String{evpnVLANID},
					},
					"vlan_id_resolved": schema.StringAttribute{
						Computed: true,
						MarkdownDescription: "The VLAN id the platform reports. It reads `\"auto\"` when " +
							"`vlan_id` is `\"auto\"`, because the API reports the id as configured.",
						PlanModifiers: []planmodifier.String{keepUnlessChanged().onceSettled(networkStates.settle)},
					},
				},
			},

			"infiniband": schema.SingleNestedAttribute{
				Optional:            true,
				MarkdownDescription: "An InfiniBand fabric network. Sets `type` to `infiniband`.",
				PlanModifiers: []planmodifier.Object{recordPkey{"Records the reported PKey after an import when configuration sets none."}, objectplanmodifier.RequiresReplaceIf(infinibandRequiresReplace,
					"Replaces the network, except for a `pkey` an import could not record.",
					"Replaces the network, except for a `pkey` an import could not record.")},
				Attributes: map[string]schema.Attribute{
					namePartition: schema.StringAttribute{
						Optional: true,
						Computed: true,
						MarkdownDescription: "Name of an operator-defined InfiniBand Partition in the " +
							"region. Required on the `nico` backend. The contract does " +
							"not gate by backend, so the server decides and this attribute cannot." +
							knownGap("No operation in the contract lists partitions, so the name comes from the operator."),
						PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
						Validators:    []validator.String{stringvalidator.LengthAtLeast(1)},
					},
					"pkey": schema.StringAttribute{
						Optional: true,
						Computed: true,
						MarkdownDescription: "Partition key in hex, e.g. `0x1234`. The `nico` backend ignores it and uses the partition " +
							"name. See `pkey_allocated`. Import can't recover the requested value. If the platform reports " +
							"a PKey, the first apply after import records the configured value without replacing the " +
							"network.",
						PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
						Validators: []validator.String{stringvalidator.RegexMatches(pkeyPattern,
							"must be 0x and hex digits, such as 0x1234")},
					},
					"pkey_allocated": schema.StringAttribute{
						Computed: true,
						MarkdownDescription: "The PKey the platform reports. Null when `pkey` isn't set, " +
							"because the API doesn't report a PKey it allocates.",
						PlanModifiers: []planmodifier.String{keepUnlessChanged().onceSettled(networkStates.settle)},
					},
					"index0": schema.BoolAttribute{
						Optional: true,
						Computed: true,
						MarkdownDescription: "Store the PKey at index 0. Unset, the provider sends no value. " +
							"When the platform reports no value, state holds `false`, the fabric's default.",
						PlanModifiers: []planmodifier.Bool{boolplanmodifier.UseStateForUnknown()},
					},
					"ip_over_ib": schema.BoolAttribute{
						Optional: true,
						Computed: true,
						MarkdownDescription: "Whether the partition takes part in IP-over-InfiniBand multicast. " +
							"Unset, the provider sends no value and the fabric applies its own default, " +
							"which is on for a UFM fabric. When the platform reports no value, state holds null.",
						PlanModifiers: []planmodifier.Bool{boolplanmodifier.UseStateForUnknown()},
					},
				},
			},

			"nvlink": schema.SingleNestedAttribute{
				Optional: true,
				MarkdownDescription: "An NVLink fabric network. Sets `type` to `nvlink`. Write " +
					"`nvlink = {}` to let the fabric bind the partition itself.",
				PlanModifiers: []planmodifier.Object{objectplanmodifier.RequiresReplace()},
				Attributes: map[string]schema.Attribute{
					namePartition: schema.StringAttribute{
						Optional: true,
						Computed: true,
						MarkdownDescription: "Name of an operator-defined NVLink Logical Partition in " +
							"the region. Omit it and the fabric binds one." +
							knownGap("No operation in the contract lists partitions, so the name comes from the operator."),
						PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
						Validators:    []validator.String{stringvalidator.LengthAtLeast(1)},
					},
				},
			},

			"type": schema.StringAttribute{
				Computed: true,
				MarkdownDescription: "`evpn`, `infiniband` or `nvlink`. Derived from which fabric " +
					"block is set, never written in configuration.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown(), networkTypeFromFabric{"Planned from which of `evpn`, `infiniband` or `nvlink` is set."}},
			},
			nameState: schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: descLifecycleState,
			},
			nameSelfLink: schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "Platform-defined reference to this network.",
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"vpc": schema.StringAttribute{
				Computed: true,
				MarkdownDescription: "The fabric VPC this network attaches to. Reported only for " +
					"cluster-provisioned networks.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			nameClusterID: schema.StringAttribute{
				Computed: true,
				MarkdownDescription: "UID of the cluster that provisioned this network. Present only " +
					"on networks the cluster lifecycle owns, which cannot be written through this " +
					"resource. A value here on an imported network means the import was a mistake.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
		},
	}
	declareReplacementGuard(&resp.Schema, networkTenantState)
}

func (r *networkResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.meta = configureMeta(req.ProviderData, &resp.Diagnostics)
}
