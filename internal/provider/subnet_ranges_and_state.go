package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/listvalidator"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/boolplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/listplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func (r *subnetResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	replaceString := []planmodifier.String{stringplanmodifier.RequiresReplace()}

	resp.Schema = scopedCreateDeleteSchema(ctx, stateHistories[subnetResourceSuffix].version(),
		"A CIDR block allocated inside a `"+ResourceName(networkResourceSuffix)+
			"` from a regional AddressPool.\n\n"+
			"**Every attribute replaces the subnet.** The API offers no update operation, so a "+
			"change to anything, a display name included, is a destroy and recreate with a new "+
			"CIDR. `exclude_ranges` is compared as addresses, so writing the same addresses another "+
			"way is not a change. The API does not report `allocate_gateway`, so after an import "+
			"that cannot infer it, the first apply records the configured value in place.\n\n"+
			"Subnets created by a cluster are not managed here. They carry a `cluster_id`, "+
			"and `DELETE` against one answers `409`.\n\n"+
			"Requires `region` and `project` on the provider.",
		"Subnet name. Omit it to generate an ID from `tf-` and 16 hex digits. The provider can use that "+
			"ID to look up a create whose reply was lost.",
		map[string]schema.Attribute{
			nameNetwork: schema.StringAttribute{
				Required: true,
				MarkdownDescription: "Id of the parent `" + ResourceName(networkResourceSuffix) +
					"`. A subnet cannot move between networks.",
				PlanModifiers: replaceString,
				Validators:    []validator.String{urlSafeIdentifier},
			},
			nameAddressPool: schema.StringAttribute{
				Required: true,
				MarkdownDescription: "URI of the regional AddressPool the CIDR is allocated from. " +
					"Must resolve in the network's region.",
				PlanModifiers: replaceString,
			},
			namePrefixLength: schema.Int64Attribute{
				Required: true,
				MarkdownDescription: "Prefix length to allocate, within the pool's " +
					"`[minPrefixLength, maxPrefixLength]`. `/31` is the RFC 3021 point-to-point " +
					"case and `/32` the single-host case, such as a control-plane VIP. When the pool " +
					"and this are known at plan, a value outside the pool's range, or larger than any " +
					"prefix it holds, fails the plan. The pool doesn't report its free space, so a pool " +
					"too full for this size still fails at create.",
				PlanModifiers: []planmodifier.Int64{int64planmodifier.RequiresReplace()},
				Validators: []validator.Int64{int64validator.Between(k0rdent.SubnetCreateRequestPrefixLengthMinimum,
					k0rdent.SubnetCreateRequestPrefixLengthMaximum)},
			},
			"allocate_gateway": schema.BoolAttribute{
				Optional: true,
				Computed: true,
				Default:  booldefault.StaticBool(false),
				MarkdownDescription: "Ask the platform to populate `gateway` with the last usable " +
					"host address. Only takes effect when the AddressPool is routable.",
				PlanModifiers: []planmodifier.Bool{boolplanmodifier.RequiresReplaceIf(replaceUnlessUnrecorded,
					"a change replaces the subnet when the prior value is known. The platform doesn't return "+
						"`allocate_gateway`. If the provider can't infer it on import, the first apply records "+
						"the configured value without replacing the subnet",
					"a change replaces the subnet when the prior value is known. The platform doesn't return "+
						"`allocate_gateway`. If the provider can't infer it on import, the first apply records "+
						"the configured value without replacing the subnet")},
			},
			nameExcludeRanges: schema.ListAttribute{
				Optional:    true,
				Computed:    true,
				ElementType: types.StringType,
				MarkdownDescription: "Addresses inside the allocated CIDR to keep out of host " +
					"allocation. A single IPv4 address (`10.0.0.4`), a CIDR (`10.0.0.0/29`) or a range " +
					"(`10.0.0.10-10.0.0.20`). Left out, it reports what the platform applied, and " +
					"removing it from configuration keeps those addresses excluded. Set it to `[]` " +
					"to clear them, which replaces the subnet.",
				Validators: []validator.List{
					describedList{listvalidator.ValueStringsAre(excludeRange), "each exclude range must be " + excludeRangeForms},
				},
				PlanModifiers: []planmodifier.List{listplanmodifier.UseStateForUnknown(), listplanmodifier.RequiresReplaceIf(replaceExcludeRanges,
					"Replaces the subnet when the excluded addresses change.",
					"Replaces the subnet when the excluded addresses change.")},
			},
			nameDisplayName: schema.StringAttribute{
				Optional:            true,
				MarkdownDescription: "Human-friendly name. The API has no update for a subnet, so even this can't change in place.",
				PlanModifiers:       replaceString,
			},
			nameDescription: schema.StringAttribute{
				Optional:            true,
				MarkdownDescription: descFreeForm,
				PlanModifiers:       replaceString,
			},

			"cidr": schema.StringAttribute{
				Computed: true,
				MarkdownDescription: "The allocated block, e.g. `10.0.1.0/24`. Chosen by the " +
					"platform from the AddressPool and empty until the subnet is `active`.",
				PlanModifiers: []planmodifier.String{keepUnlessChanged().onceSettled(subnetStates.settle)},
			},
			nameGateway: schema.StringAttribute{
				Computed: true,
				MarkdownDescription: "The resolved gateway address, when `allocate_gateway` was set " +
					"and the pool is routable. Null otherwise.",
				PlanModifiers: []planmodifier.String{keepUnlessChanged().onceSettled(subnetStates.settle)},
			},
			nameIPVersion: schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "IP family of the allocated CIDR. IPv4 only, today.",
				PlanModifiers:       []planmodifier.String{keepUnlessChanged().onceSettled(subnetStates.settle)},
			},
			nameState: schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: descLifecycleState,
			},
			nameSelfLink: schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "Platform-defined reference to this subnet.",
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			nameClusterID: schema.StringAttribute{
				Computed: true,
				MarkdownDescription: "UID of the cluster that provisioned this subnet. Present only " +
					"on subnets the cluster lifecycle owns, which cannot be written through this " +
					"resource.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
		})
	declareReplacementGuard(&resp.Schema, subnetTenantState)
}
