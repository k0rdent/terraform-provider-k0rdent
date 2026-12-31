package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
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
	const evpnChange = "Replaces the network unless the only difference is a `vlan_id` the allocated id satisfies."
	const infinibandChange = "Replaces the network, except for a `pkey` an import could not record."
	resp.Schema = schema.Schema{
		Version: stateHistories[networkResourceSuffix].version(),
		MarkdownDescription: "A tenant fabric network for subnets: Ethernet (EVPN), InfiniBand, or NVLink. " +
			"Node pools can't attach to networks created by this resource.\n\n" +
			"Exactly one of `evpn`, `infiniband` or `nvlink` must be set, and it is the " +
			"one that decides the network's `type`. You can change `display_name`, `description` and `tags` " +
			"in place. Other changes replace the network because the API can't update a fabric.\n\nNetworks " +
			"created by a cluster are not managed here. They carry a `cluster_id`, and the tenant API " +
			"answers `409` to any write against them.\n\nRequires `region` and `project` on the provider.",
		Blocks: map[string]schema.Block{
			nameTimeouts: createUpdateDeleteTimeouts(ctx),
		},
		Attributes: map[string]schema.Attribute{
			nameRegion:               regionAttribute(),
			nameProject:              projectAttribute(),
			onCreateTimeoutAttribute: onCreateTimeoutSchemaAttributeFor("network"),
			adoptUIDAttribute:        adoptUIDSchemaAttribute(nameNetwork, true),
			createTokenAttribute:     withRecoveryText(durableCreateTokenAttribute("network"), networkRecoveryText),
			"id": derivableIDAttribute("Network name, and the id this resource is imported by. Set it, or set `create_token` " +
				"and the provider derives it, the same on every retry. Cannot be changed after creation."),
			nameDisplayName: metadataStringAttribute("Human-friendly name. One of three mutable fields."),
			nameDescription: metadataStringAttribute(descFreeForm),
			"tags": schema.MapAttribute{
				Optional:    true,
				ElementType: types.StringType,
				MarkdownDescription: "User-defined labels. Terraform owns the whole map, and the next apply removes a tag set another way. " +
					"The platform keeps `systemTags` separately. The resource doesn't expose " +
					"them, so platform writes can't conflict with configured tags.",
				Validators: tagValidators(),
			},
			tagsAllAttribute: tagsAllSchemaAttribute(""),

			nameEVPNFabric: schema.SingleNestedAttribute{
				Optional:            true,
				MarkdownDescription: "An Ethernet fabric network. Sets `type` to `evpn`.",
				PlanModifiers:       []planmodifier.Object{managedEVPNDefaults{"DHCP defaults to false on a managed network"}, objectplanmodifier.RequiresReplaceIf(evpnRequiresReplace, evpnChange, evpnChange)},
				Attributes: map[string]schema.Attribute{
					"service_type": schema.StringAttribute{
						Required:            true,
						MarkdownDescription: "`l2vpn` for an L2 EVPN fabric, `l3vpn` for an L3 one.",
						Validators:          []validator.String{oneOfEnum(k0rdent.NetworkCreateRequestEVPNEvpnTypeValues())},
					},
					"mtu": schema.Int64Attribute{
						Optional: true,
						Computed: true,
						MarkdownDescription: "Maximum transmission unit. The platform applies its own when unset. " +
							"Removing it from configuration keeps the current value.",
						PlanModifiers: []planmodifier.Int64{int64planmodifier.UseStateForUnknown()},
						Validators: []validator.Int64{int64validator.Between(
							k0rdent.NetworkCreateRequestEVPNMtuMinimum, k0rdent.NetworkCreateRequestEVPNMtuMaximum)},
					},
					"dhcp_enabled": schema.BoolAttribute{
						Optional: true,
						Computed: true,
						MarkdownDescription: "Whether DHCP serves addresses on this network. When the platform " +
							"reports no value, as for a network created without one, state holds `false`, the " +
							"fabric's default. Left out, a takeover keeps the network's current setting. " +
							"Set `dhcp_enabled = true` to keep DHCP enabled in later plans.",
						PlanModifiers: []planmodifier.Bool{boolplanmodifier.UseStateForUnknown()},
					},
					"dns_servers": schema.ListAttribute{
						Optional:    true,
						Computed:    true,
						ElementType: types.StringType,
						MarkdownDescription: "Resolver addresses, in order. A List rather than a Set " +
							"because resolver order is significant. Removing it from configuration keeps the current servers.",
						PlanModifiers: []planmodifier.List{listplanmodifier.UseStateForUnknown()},
					},
					"vlan_id": schema.StringAttribute{
						Optional: true,
						Computed: true,
						MarkdownDescription: "VLAN id as a string, e.g. `\"100\"`, or `\"auto\"` to let " +
							"the platform allocate one. The API doesn't report the id it allocates. " +
							"Removing it from configuration keeps the current id.",
						PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown(), autoKeepsAllocated{"Keeps the allocated VLAN id in state when configuration asks for \"auto\"."}},
						Validators:    []validator.String{evpnVLANID},
					},
					"vlan_id_resolved": schema.StringAttribute{
						Computed: true,
						MarkdownDescription: "The VLAN id the platform reports. It reads `\"auto\"` when " +
							"`vlan_id` is `\"auto\"`, because the API reports the id as configured.",
						PlanModifiers: []planmodifier.String{resolvedNetworkVLAN{keepUnlessChanged().onceSettled(networkStates.settle)}},
					},
				},
			},

			nameInfiniBandFabric: schema.SingleNestedAttribute{
				Optional:            true,
				MarkdownDescription: "An InfiniBand fabric network. Sets `type` to `infiniband`.",
				PlanModifiers:       []planmodifier.Object{recordPkey{"Records the reported PKey after an import when configuration sets none."}, objectplanmodifier.RequiresReplaceIf(infinibandRequiresReplace, infinibandChange, infinibandChange)},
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
					"pkey_allocated": computedResourceString("The PKey the platform reports. Null when `pkey` isn't set, "+
						"because the API doesn't report a PKey it allocates.", keepUnlessChanged().onceSettled(networkStates.settle)),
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

			nameNVLinkFabric: schema.SingleNestedAttribute{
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

			"type": computedResourceString("`evpn`, `infiniband` or `nvlink`. Derived from which fabric "+
				"block is set, never written in configuration.", stringplanmodifier.UseStateForUnknown(), networkTypeFromFabric{"Planned from which of `evpn`, `infiniband` or `nvlink` is set."}),
			nameState:    computedResourceString(descLifecycleState),
			"uid":        uidAttribute(nameNetwork),
			nameSelfLink: computedStringUseStateForUnknown("Platform-defined reference to this network."),
			"vpc": computedStringUseStateForUnknown("The fabric VPC this network attaches to. Reported only for " +
				"cluster-provisioned networks."),
			nameClusterID: computedStringUseStateForUnknown("UID of the cluster that provisioned this network. Present only " +
				"on networks the cluster lifecycle owns, which cannot be written through this " +
				"resource. A value here on an imported network means the import was a mistake."),
		},
	}
	declareReplacementGuard(&resp.Schema, networkTenantState, &resp.Diagnostics)
}
