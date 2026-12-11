package provider

import (
	"context"
	"fmt"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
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
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

const networkProvisioning = "the network to finish provisioning"

var (
	_ resource.Resource                   = (*networkResource)(nil)
	_ resource.ResourceWithConfigure      = (*networkResource)(nil)
	_ resource.ResourceWithImportState    = (*networkResource)(nil)
	_ resource.ResourceWithIdentity       = (*networkResource)(nil)
	_ resource.ResourceWithModifyPlan     = (*networkResource)(nil)
	_ resource.ResourceWithValidateConfig = (*networkResource)(nil)
	_ resource.ResourceWithUpgradeState   = (*networkResource)(nil)
)

func newNetworkResource() resource.Resource {
	return &networkResource{}
}

type networkResource struct {
	meta *Meta
}

type networkModel struct {
	ID           types.String        `tfsdk:"id"`
	Region       types.String        `tfsdk:"region"`
	Project      types.String        `tfsdk:"project"`
	CreateToken  types.String        `tfsdk:"create_token"`
	DisplayName  types.String        `tfsdk:"display_name"`
	Description  types.String        `tfsdk:"description"`
	Tags         types.Map           `tfsdk:"tags"`
	TagsAll      types.Map           `tfsdk:"tags_all"`
	EVPN         *networkEVPNModel   `tfsdk:"evpn"`
	InfiniBand   *networkIBModel     `tfsdk:"infiniband"`
	NVLink       *networkNVLinkModel `tfsdk:"nvlink"`
	Type         types.String        `tfsdk:"type"`
	State        types.String        `tfsdk:"state"`
	SelfLink     types.String        `tfsdk:"self_link"`
	VPC          types.String        `tfsdk:"vpc"`
	ClusterID    types.String        `tfsdk:"cluster_id"`
	Timeouts     timeouts.Value      `tfsdk:"timeouts"`
	AllowReplace types.Bool          `tfsdk:"allow_replace"`

	uid string
}

func (m networkModel) metadata() tenantMetadata {
	return tenantMetadata{
		DisplayName: m.DisplayName,
		Description: m.Description,
		Tags:        m.Tags,
		TagsAll:     m.TagsAll,
	}
}

type networkEVPNModel struct {
	ServiceType    types.String `tfsdk:"service_type"`
	MTU            types.Int64  `tfsdk:"mtu"`
	DHCPEnabled    types.Bool   `tfsdk:"dhcp_enabled"`
	DNSServers     types.List   `tfsdk:"dns_servers"`
	VlanID         types.String `tfsdk:"vlan_id"`
	VlanIDResolved types.String `tfsdk:"vlan_id_resolved"`
}

type networkIBModel struct {
	Partition     types.String `tfsdk:"partition"`
	Pkey          types.String `tfsdk:"pkey"`
	PkeyAllocated types.String `tfsdk:"pkey_allocated"`
	Index0        types.Bool   `tfsdk:"index0"`
	IPOverIB      types.Bool   `tfsdk:"ip_over_ib"`
}

type networkNVLinkModel struct {
	Partition types.String `tfsdk:"partition"`
}

func (r *networkResource) Metadata(_ context.Context, _ resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = ResourceName(networkResourceSuffix)
}

func (r *networkResource) UpgradeState(context.Context) map[int64]resource.StateUpgrader {
	return stateHistories[networkResourceSuffix].upgraders()
}

func (r *networkResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Version: stateHistories[networkResourceSuffix].version(),
		MarkdownDescription: "A tenant fabric network: an Ethernet (EVPN), InfiniBand or NVLink " +
			"segment that subnets are allocated inside.\n\n" +
			"Exactly one of `evpn`, `infiniband` or `nvlink` must be set, and it is the one that " +
			"decides the network's `type`. Everything except `display_name`, `description` and " +
			"`tags` is immutable: the API offers no way to change a fabric in place, so a change " +
			"anywhere else replaces the network.\n\n" +
			"Networks created by a cluster are not managed here. They carry a `cluster_id`, " +
			"and the tenant API answers `409` to any write against them.\n\n" +
			"Requires `region` and `project` on the provider.",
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
				MarkdownDescription: "A durable token for recovering an interrupted network create. Set `id` and supply " +
					"the same token before the first apply and on every retry. If the platform created the network " +
					"before Terraform saved state, the next apply reads that `id`, `region` and `project` and adopts " +
					"the network only when the token matches and the platform reports its UID. Use a different token " +
					"for each intended network. Terraform keeps this value out of plan and state. Use an ephemeral input " +
					"variable when applying a saved plan. The platform stores the value in its create-token tag and " +
					"returns it on reads. It is used on create and recovery. Updates preserve the existing tag.",
			},
			"id": generatedIDAttribute("Network name, and the id this resource is imported by. " +
				"Omit it and the provider generates one, `tf-` and 16 hex digits, so that a " +
				"create whose answer is lost can be read back rather than sent twice. Cannot be " +
				"changed after creation."),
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
				MarkdownDescription: "User-defined labels. The platform keeps its own `systemTags` " +
					"separately and they are not exposed here, so nothing the platform writes can " +
					"collide with a tag set in configuration.",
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
						MarkdownDescription: "Partition key in hex, e.g. `0x1234`. The `nico` backend ignores it " +
							"and uses the partition name. See `pkey_allocated`. An import cannot recover the " +
							"requested value, so when the platform reports a PKey, the first apply after one " +
							"records the configured value without replacing the network.",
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

func (r *networkResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	set, unknown := fabricBlocksIn(ctx, req.Config.GetAttribute, &resp.Diagnostics)
	switch {
	case resp.Diagnostics.HasError(), len(set) == 1, unknown && len(set) < 2:
		return
	case len(set) == 0:
		resp.Diagnostics.AddError(
			"A network needs a fabric",
			"Set exactly one of `evpn`, `infiniband` or `nvlink`. The one you set decides the "+
				"network's `type`, which is why there is no `type` to write.",
		)
	default:
		names := make([]string, len(set))
		for i, f := range set {
			names[i] = f.block
		}
		resp.Diagnostics.AddError(
			"A network has one fabric, not several",
			fmt.Sprintf("`%s` are all set. A network is one of the three, and the platform has no "+
				"request body that carries two.", joinWithAnd(names)),
		)
	}
}

type networkFabric struct{ block, kind string }

var networkFabrics = []networkFabric{
	{"evpn", string(k0rdent.NetworkEVPNTypeEvpn)},
	{"infiniband", string(k0rdent.NetworkInfiniBandTypeInfiniband)},
	{"nvlink", string(k0rdent.NetworkNVLinkTypeNvlink)},
}

func fabricBlocksIn(ctx context.Context, read func(context.Context, path.Path, any) diag.Diagnostics, diags *diag.Diagnostics) (set []networkFabric, unknown bool) {
	for _, f := range networkFabrics {
		var block types.Object
		diags.Append(read(ctx, path.Root(f.block), &block)...)
		switch {
		case diags.HasError():
			return nil, false
		case block.IsUnknown():
			unknown = true
		case !block.IsNull():
			set = append(set, f)
		}
	}
	return set, unknown
}

type networkTypeFromFabric struct{ described }

func (networkTypeFromFabric) PlanModifyString(ctx context.Context, req planmodifier.StringRequest, resp *planmodifier.StringResponse) {
	if set, unknown := fabricBlocksIn(ctx, req.Plan.GetAttribute, &resp.Diagnostics); len(set) == 1 && !unknown {
		resp.PlanValue = types.StringValue(set[0].kind)
	}
}

// "auto" is satisfied by any allocated id, and a configured id by the same one reached through "auto".
func evpnRequiresReplace(ctx context.Context, req planmodifier.ObjectRequest, resp *objectplanmodifier.RequiresReplaceIfFuncResponse) {
	if fabricChanged(req) {
		resp.RequiresReplace = true
		return
	}
	var plan, state networkEVPNModel
	resp.Diagnostics.Append(req.PlanValue.As(ctx, &plan, basetypes.ObjectAsOptions{})...)
	resp.Diagnostics.Append(req.StateValue.As(ctx, &state, basetypes.ObjectAsOptions{})...)
	if resp.Diagnostics.HasError() {
		return
	}
	if v := plan.VlanID; !v.IsUnknown() && (v.ValueString() == "auto" || v.Equal(state.VlanIDResolved)) {
		plan.VlanID = state.VlanID
	}
	resp.RequiresReplace = !sameObject(ctx, plan, req, &resp.Diagnostics)
}

// An import records no pkey, so the first one configured is recorded rather than replaced.
func infinibandRequiresReplace(ctx context.Context, req planmodifier.ObjectRequest, resp *objectplanmodifier.RequiresReplaceIfFuncResponse) {
	if fabricChanged(req) {
		resp.RequiresReplace = true
		return
	}
	var plan, state networkIBModel
	resp.Diagnostics.Append(req.PlanValue.As(ctx, &plan, basetypes.ObjectAsOptions{})...)
	resp.Diagnostics.Append(req.StateValue.As(ctx, &state, basetypes.ObjectAsOptions{})...)
	if resp.Diagnostics.HasError() {
		return
	}
	if state.Pkey.IsNull() && !state.PkeyAllocated.IsNull() && !state.PkeyAllocated.IsUnknown() &&
		!plan.Pkey.IsNull() && !plan.Pkey.IsUnknown() {
		if !plan.Pkey.Equal(state.PkeyAllocated) {
			resp.Diagnostics.AddAttributeWarning(req.Path.AtName("pkey"),
				"Recording the configured `pkey` without replacing the network",
				fmt.Sprintf("The configuration says %s and the platform reports %s. The `nico` backend "+
					"ignores a requested PKey, so the provider cannot tell that from a network created with a "+
					"different one. If it really differs, replace the network with "+
					"`terraform apply -replace`.", plan.Pkey, state.PkeyAllocated))
		}
		plan.Pkey = state.Pkey
	}
	resp.RequiresReplace = !sameObject(ctx, plan, req, &resp.Diagnostics)
}

type autoKeepsAllocated struct{ described }

func (autoKeepsAllocated) PlanModifyString(_ context.Context, req planmodifier.StringRequest, resp *planmodifier.StringResponse) {
	if req.ConfigValue.ValueString() == "auto" && !req.StateValue.IsNull() && !req.StateValue.IsUnknown() {
		resp.PlanValue = req.StateValue
	}
}

type recordPkey struct{ described }

func (recordPkey) PlanModifyObject(ctx context.Context, req planmodifier.ObjectRequest, resp *planmodifier.ObjectResponse) {
	if req.StateValue.IsNull() || req.PlanValue.IsNull() || req.PlanValue.IsUnknown() || req.ConfigValue.IsNull() {
		return
	}
	var plan, state, config networkIBModel
	resp.Diagnostics.Append(req.PlanValue.As(ctx, &plan, basetypes.ObjectAsOptions{})...)
	resp.Diagnostics.Append(req.StateValue.As(ctx, &state, basetypes.ObjectAsOptions{})...)
	resp.Diagnostics.Append(req.ConfigValue.As(ctx, &config, basetypes.ObjectAsOptions{})...)
	if resp.Diagnostics.HasError() || !state.Pkey.IsNull() || !config.Pkey.IsNull() {
		return
	}
	plan.Pkey = state.PkeyAllocated
	obj, d := types.ObjectValueFrom(ctx, req.PlanValue.AttributeTypes(ctx), plan)
	resp.Diagnostics.Append(d...)
	resp.PlanValue = obj
}

func fabricChanged(req planmodifier.ObjectRequest) bool {
	return req.PlanValue.IsNull() || req.StateValue.IsNull() || req.PlanValue.IsUnknown()
}

// The block's modifiers run before its attributes' UseStateForUnknown, so an attribute the
// configuration leaves unset is still unknown here and counts as unchanged.
func sameObject(ctx context.Context, model any, req planmodifier.ObjectRequest, diags *diag.Diagnostics) bool {
	got, d := types.ObjectValueFrom(ctx, req.StateValue.AttributeTypes(ctx), model)
	diags.Append(d...)
	if diags.HasError() {
		return false
	}
	prior, config := req.StateValue.Attributes(), req.ConfigValue.Attributes()
	for name, v := range got.Attributes() {
		if v.IsUnknown() && config[name] != nil && config[name].IsNull() {
			continue
		}
		if !v.Equal(prior[name]) {
			return false
		}
	}
	return true
}

func (r *networkResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.meta = configureMeta(req.ProviderData, &resp.Diagnostics)
}

func (r *networkResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	defer guardPlan(ctx, r, networkTenantState, req, resp)
	modifyScopePlan(ctx, r.meta, req, resp)
	planTagsAllOwned(ctx, r.meta, nameNetwork, nameClusterID, "", req, resp)
	refusePlatformOwned(ctx, nameClusterID, "", []string{nameDisplayName, nameDescription, "tags"}, req, resp)
	refuseOwnedCreate(ctx, r.meta, ownedKind{nameNetwork, ResourceName(networkResourceSuffix), nameClusterID},
		func(ctx context.Context, target clusterTarget, id string) (string, string, bool) {
			view, _, _, err := r.reader(target, id)(ctx)
			if err != nil || view == nil || stateString(view.clusterID) == "" {
				return "", "", false
			}
			return *view.clusterID, scopedImportID(target)(id), true
		}, req, resp)
	if resp.Diagnostics.HasError() {
		return
	}

	if req.State.Raw.IsNull() && !resp.Plan.Raw.IsNull() {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(nameClusterID), types.StringNull())...)
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("vpc"), types.StringNull())...)
	}

	planResume(ctx, req, resp)
	planSettledState(ctx, networkStates.settle, req, resp)
}

func (r *networkResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	defer recordOptIn(ctx, req.Plan, &resp.State, &resp.Diagnostics)
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State)
	var plan networkModel
	ctx, cancel, target, ok := beginScoped(ctx, req.Plan.Get, timeouts.Value.Create, &resp.Diagnostics, r.meta, networkStates, &plan)
	if !ok {
		return
	}
	defer cancel()

	key := networkCreateKey(ctx, req.Config, plan.ID, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	body, diags := networkCreateRequest(ctx, plan, key)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	create := convergingCreate{
		key: key, kind: nameNetwork, what: "create the network",
		resourceName:     ResourceName(networkResourceSuffix),
		importID:         scopedImportID(target),
		lookupBeforeSend: key.durableToken,
		send: func(ctx context.Context) createAnswer {
			response, err := r.meta.Client.CreateNetworkWithResponse(ctx, target.region, target.project, body)
			return createAnswerFrom(response, err, func(created *k0rdent.Network) (string, string) {
				view := networkIdentity(created)
				return view.id, view.uid
			})
		},
		lookup: func(ctx context.Context, id string) createLookup {
			read := func(ctx context.Context) (*k0rdent.Network, *http.Response, []byte, error) {
				return r.getNetwork(ctx, target, id)
			}
			return lookupCreate(ctx, read, func(found *k0rdent.Network) (string, string) {
				view := networkIdentity(found)
				return view.createProof(key, id), view.uid
			})
		},
	}
	createFinish[networkModel]{
		operation: "createNetwork", target: target,
		wait: func(ctx context.Context, id string) error {
			return r.waitForSettled(ctx, target, id, networkProvisioning)
		},
		read: func(ctx context.Context, id string) (networkModel, bool, diag.Diagnostics) {
			return r.read(ctx, target, id, plan)
		},
	}.run(ctx, create, req.Plan, &resp.State, resp.Private, &resp.Diagnostics)
}

func networkCreateKey(ctx context.Context, config tfsdk.Config, id types.String, diags *diag.Diagnostics) createKey {
	token := configuredCreateToken(ctx, config, diags)
	switch {
	case diags.HasError():
		return createKey{}
	case token.IsNull():
		key, err := newCreateKey(id, true)
		if err != nil {
			addCreateKeyError(diags, nameNetwork, err)
		}
		return key
	case token.ValueString() == "" || id.ValueString() == "":
		diags.AddError("Network recovery needs a known id and create token",
			"Set `id` and pass the original, non-empty `create_token` when applying. No network write was sent.")
		return createKey{}
	default:
		return createKey{id: id.ValueString(), token: token.ValueString(), durableToken: true}
	}
}

func networkIdentity(network *k0rdent.Network) networkView {
	if network == nil {
		return networkView{}
	}
	view, err := networkViewOf(*network)
	if err != nil {
		return networkView{}
	}
	return view
}

func (v networkView) createProof(key createKey, id string) string {
	if key.durableToken && (v.id != id || stateString(v.clusterID) != "") {
		return ""
	}
	return createTokenOf(v.tags)
}

func (r *networkResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	defer recordOptIn(ctx, req.State, &resp.State, &resp.Diagnostics)
	r.ops().Read(ctx, req, resp)
}

func (r *networkResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State)
	defer recordUpdatedOptIn(ctx, req, resp)
	if onlyOptIn(req) {
		return
	}
	o := r.ops()
	update, ok := beginScopedUpdate(ctx, o, req, resp, networkProvisioning)
	if !ok {
		return
	}
	defer update.cancel()
	ctx, plan, state, target := update.ctx, update.plan, update.prior, update.target
	id := state.ID.ValueString()
	md, changed := update.metadata, update.changed

	if changed {
		if !r.patchNetworkMetadata(ctx, target, state, req.Private, md, &resp.Diagnostics) {
			return
		}
	} else if state.State.ValueString() == creatingState {
		// Imported mid-create with only a fabric value to record: nothing is sent, but the create is waited for.
		if err := r.waitForSettled(ctx, target, id, networkProvisioning); err != nil {
			addWaitError(&resp.Diagnostics, "The network did not finish provisioning", err)
			return
		}
	}

	o.readBack(ctx, target, plan, state, "the network to settle", "The network did not settle after the change", resp)
}

func (r *networkResource) patchNetworkMetadata(ctx context.Context, target clusterTarget, prior networkModel,
	private privateState, md metadataFields, diags *diag.Diagnostics) bool {
	id := prior.ID.ValueString()
	if !r.keepNetworkCreateToken(ctx, target, id, private, &md, diags) {
		return false
	}
	updated, err := r.meta.Client.UpdateNetworkWithResponse(ctx, target.region, target.project, id,
		k0rdent.NetworkUpdateRequest{DisplayName: md.DisplayName, Description: md.Description, Tags: md.Tags})
	if err != nil || updated.JSON200 == nil {
		httpResp, respBody := updated.HTTPResult()
		addAPIError(diags, "update the network", httpResp, respBody, err)
		return false
	}
	// The PATCH leaves a failed network failed, so only a new failure is waited on.
	answer, err := networkViewOf(*updated.JSON200)
	if err == nil && answer.state == string(k0rdent.NetworkEVPNStateFailed) &&
		prior.State.ValueString() == string(k0rdent.NetworkEVPNStateFailed) {
		return true
	}
	if err := r.waitForSettled(ctx, target, id, "the network to settle"); err != nil {
		addWaitError(diags, "The network did not settle after the change", err)
		return false
	}
	return true
}

// A tag PATCH replaces the map, so the create token tag is read back and sent with it.
func (r *networkResource) keepNetworkCreateToken(ctx context.Context, target clusterTarget, id string,
	private privateState, md *metadataFields, diags *diag.Diagnostics) bool {
	if md.Tags == nil {
		return true
	}
	view, readDiags := readObject(ctx, nameNetwork, r.reader(target, id))
	diags.Append(readDiags...)
	if diags.HasError() {
		return false
	}
	if view == nil {
		diags.AddError("The network disappeared before the update", fmt.Sprintf(
			"Reading %q before updating its tags answered 404. No update was sent. Run a fresh plan to reconcile state.", id))
		return false
	}
	if _, same := heldObject(ctx, private, view.uid); !same {
		diags.AddError("The network changed identity before the update", fmt.Sprintf(
			"The network %q now has a different UID. No update was sent. Run a fresh plan to reconcile state.", id))
		return false
	}
	md.Tags = keepCreateToken(md.Tags, createTokenOf(view.tags))
	return true
}

func (r *networkResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	r.ops().Delete(ctx, req, resp, func(t clusterTarget, at networkModel) func(context.Context) (*http.Response, []byte, error) {
		return func(ctx context.Context) (*http.Response, []byte, error) {
			return rawWriteResult(r.meta.Client.DeleteNetworkWithResponse(ctx, t.region, t.project, at.ID.ValueString()))
		}
	})
}

func (r *networkResource) ops() scopedOps[networkModel, networkView] {
	return scopedOps[networkModel, networkView]{
		meta: r.meta, states: networkStates, ownedBy: nameClusterID,
		reader: func(t clusterTarget, at networkModel) stateRead[networkView] { return r.reader(t, at.ID.ValueString()) },
		read: func(ctx context.Context, t clusterTarget, at, prior networkModel) (networkModel, bool, diag.Diagnostics) {
			return r.read(ctx, t, at.ID.ValueString(), prior)
		},
	}
}

func (m networkModel) scoped() scopedFields {
	return scopedFields{m.Region, m.Project, m.ID.ValueString(), m.uid, m.State, m.Timeouts}
}

func (r *networkResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	importScoped(ctx, r.meta, importForm{
		resource: ResourceName(networkResourceSuffix),
		key:      "id",
	}, req, resp)
}

func (r *networkResource) IdentitySchema(_ context.Context, _ resource.IdentitySchemaRequest, resp *resource.IdentitySchemaResponse) {
	resp.IdentitySchema = scopedIdentitySchema("id", "")
}

func (r *networkResource) read(ctx context.Context, target clusterTarget, id string, prior networkModel) (networkModel, bool, diag.Diagnostics) {
	got, diags := readObject(ctx, nameNetwork, func(ctx context.Context) (*k0rdent.Network, *http.Response, []byte, error) {
		return r.getNetwork(ctx, target, id)
	})
	if got == nil {
		return networkModel{}, false, diags
	}
	out, d := networkStateFrom(ctx, *got, prior, r.meta.defaultTags())
	diags.Append(d...)
	return out, true, diags
}

func (r *networkResource) waitForSettled(ctx context.Context, target clusterTarget, id, what string) error {
	return networkStates.awaitSettled(ctx, r.meta.Wait, what, r.reader(target, id))
}

func (r *networkResource) reader(target clusterTarget, id string) stateRead[networkView] {
	return func(ctx context.Context) (*networkView, *http.Response, []byte, error) {
		got, response, body, err := r.getNetwork(ctx, target, id)
		if got == nil {
			return nil, response, body, err
		}
		view, err := networkViewOf(*got)
		if err != nil {
			return nil, nil, nil, err
		}
		return &view, response, body, nil
	}
}

func (r *networkResource) getNetwork(ctx context.Context, target clusterTarget, id string) (*k0rdent.Network, *http.Response, []byte, error) {
	return readJSON200(r.meta.Client.GetNetworkWithResponse(ctx, target.region, target.project, id))
}

var networkStates = stateKind[networkView]{
	name:     nameNetwork,
	resource: networkResourceSuffix,
	deleting: string(k0rdent.NetworkEVPNStateDeleting),
	// The platform starts a delete only from active or failed, though the contract doesn't say so.
	busy:  []string{string(k0rdent.NetworkEVPNStateCreating), string(k0rdent.NetworkEVPNStateUpdating)},
	state: func(v networkView) (string, bool) { return v.state, v.state != "" },
	detail: func(v networkView) string {
		return stateDetail(v.stateMessage, reasonString(v.stateReason))
	},
	settle: stateTable{
		missing: stateRule{verdict: settled},
		states: map[string]stateRule{
			string(k0rdent.NetworkEVPNStateActive):   {verdict: settled},
			string(k0rdent.NetworkEVPNStateCreating): {verdict: keepWaiting},
			string(k0rdent.NetworkEVPNStateUpdating): {verdict: keepWaiting},
			string(k0rdent.NetworkEVPNStateDeleting): {verdict: keepWaiting},
			string(k0rdent.NetworkEVPNStateFailed):   {verdict: failsTerminally, detail: true},
		},
	},
	// The contract doesn't promise deleting as soon as a delete is accepted, so earlier states fail provisionally.
	delete: stateTable{
		missing: stateRule{verdict: keepWaiting},
		states: map[string]stateRule{
			string(k0rdent.NetworkEVPNStateDeleting): {verdict: keepWaiting},
			string(k0rdent.NetworkEVPNStateFailed):   {verdict: failsProvisionally, detail: true},
			string(k0rdent.NetworkEVPNStateActive):   {verdict: failsProvisionally, says: afterDelete},
			string(k0rdent.NetworkEVPNStateCreating): {verdict: failsProvisionally, says: afterDelete},
			string(k0rdent.NetworkEVPNStateUpdating): {verdict: failsProvisionally, says: afterDelete},
		},
	},
}

type networkView struct {
	kind         string
	id           string
	displayName  *string
	description  *string
	tags         *map[string]string
	selfLink     *string
	uid          string
	vpc          *string
	clusterID    *string
	state        string
	stateMessage *string
	stateReason  *k0rdent.StateReason

	evpn *k0rdent.NetworkEVPN
	ib   *k0rdent.NetworkInfiniBand
	nv   *k0rdent.NetworkNVLink
}

func networkViewOf(n k0rdent.Network) (networkView, error) {
	kind, err := n.Discriminator()
	if err != nil {
		return networkView{}, fmt.Errorf("the network's `type` could not be read: %w", err)
	}

	var view networkView
	switch kind {
	case string(k0rdent.NetworkEVPNTypeEvpn):
		v, asErr := n.AsNetworkEVPN()
		view, err = networkView{
			kind: kind, id: deref(v.Id), displayName: v.DisplayName, description: v.Description,
			tags: v.Tags, selfLink: v.SelfLink, uid: uidOf(v.Uid), vpc: v.Vpc, clusterID: v.ClusterId,
			state: stateString(v.State), stateMessage: v.StateMessage, stateReason: v.StateReason,
			evpn: &v,
		}, asErr
	case string(k0rdent.NetworkInfiniBandTypeInfiniband):
		v, asErr := n.AsNetworkInfiniBand()
		view, err = networkView{
			kind: kind, id: deref(v.Id), displayName: v.DisplayName, description: v.Description,
			tags: v.Tags, selfLink: v.SelfLink, uid: uidOf(v.Uid), vpc: v.Vpc, clusterID: v.ClusterId,
			state: stateString(v.State), stateMessage: v.StateMessage, stateReason: v.StateReason,
			ib: &v,
		}, asErr
	case string(k0rdent.NetworkNVLinkTypeNvlink):
		v, asErr := n.AsNetworkNVLink()
		view, err = networkView{
			kind: kind, id: deref(v.Id), displayName: v.DisplayName, description: v.Description,
			tags: v.Tags, selfLink: v.SelfLink, uid: uidOf(v.Uid), vpc: v.Vpc, clusterID: v.ClusterId,
			state: stateString(v.State), stateMessage: v.StateMessage, stateReason: v.StateReason,
			nv: &v,
		}, asErr
	default:
		err = fmt.Errorf(
			"the platform reports a network of type %q, which this provider does not recognise. "+
				"Either the landscape is running a newer API than this provider was built against, "+
				"or the value is a typo upstream", kind)
	}
	if err != nil {
		return networkView{}, err
	}
	return view, nil
}

func networkCreateRequest(ctx context.Context, plan networkModel, key createKey) (k0rdent.NetworkCreateRequest, diag.Diagnostics) {
	var (
		body  k0rdent.NetworkCreateRequest
		diags diag.Diagnostics
	)

	md, d := plan.metadata().create(ctx)
	diags.Append(d...)
	if diags.HasError() {
		return body, diags
	}
	tags := key.tagged(md.Tags)

	var (
		fabric string
		err    error
	)
	switch {
	case plan.EVPN != nil:
		req := k0rdent.NetworkCreateRequestEVPN{
			Id:          &key.id,
			DisplayName: md.DisplayName,
			Description: md.Description,
			Tags:        tags,
			Type:        k0rdent.NetworkCreateRequestEVPNTypeEvpn,
			DhcpEnabled: optionalBool(plan.EVPN.DHCPEnabled),
		}
		req.Evpn.Type = k0rdent.NetworkCreateRequestEVPNEvpnType(plan.EVPN.ServiceType.ValueString())
		req.Mtu = optionalInt(plan.EVPN.MTU)
		servers, dnsDiags := optionalStringList(ctx, plan.EVPN.DNSServers)
		if dnsDiags.HasError() {
			diags.Append(dnsDiags...)
			return body, diags
		}
		req.DnsServers = servers
		if vlan := optionalString(plan.EVPN.VlanID); vlan != nil {
			req.Vlan = zeroPtr(req.Vlan)
			req.Vlan.Id = vlan
		}
		fabric, err = "EVPN", body.FromNetworkCreateRequestEVPN(req)

	case plan.InfiniBand != nil:
		req := k0rdent.NetworkCreateRequestInfiniBand{
			Id:          &key.id,
			DisplayName: md.DisplayName,
			Description: md.Description,
			Tags:        tags,
			Type:        k0rdent.NetworkCreateRequestInfiniBandTypeInfiniband,
		}
		req.Infiniband.Partition = optionalString(plan.InfiniBand.Partition)
		req.Infiniband.Pkey = optionalString(plan.InfiniBand.Pkey)
		req.Infiniband.Index0 = optionalBool(plan.InfiniBand.Index0)
		req.Infiniband.IpOverIb = optionalBool(plan.InfiniBand.IPOverIB)
		fabric, err = "InfiniBand", body.FromNetworkCreateRequestInfiniBand(req)

	case plan.NVLink != nil:
		req := k0rdent.NetworkCreateRequestNVLink{
			Id:          &key.id,
			DisplayName: md.DisplayName,
			Description: md.Description,
			Tags:        tags,
			Type:        k0rdent.NetworkCreateRequestNVLinkTypeNvlink,
		}
		// With no partition the block is omitted, which is how the contract asks the fabric to bind one.
		if partition := optionalString(plan.NVLink.Partition); partition != nil {
			req.Nvlink = zeroPtr(req.Nvlink)
			req.Nvlink.Partition = partition
		}
		fabric, err = "NVLink", body.FromNetworkCreateRequestNVLink(req)

	default:
		diags.AddError(
			"A network reached create with no fabric",
			"This is always a bug in the provider: ValidateConfig should have rejected it.",
		)
	}
	if err != nil {
		diags.AddError("The "+fabric+" network request could not be encoded", err.Error())
	}

	return body, diags
}

func networkStateFrom(ctx context.Context, n k0rdent.Network, prior networkModel, defaults defaultTags) (networkModel, diag.Diagnostics) {
	var diags diag.Diagnostics

	view, err := networkViewOf(n)
	if err != nil {
		diags.AddError("The network could not be read", redactDiagnosticText(err.Error()))
		return networkModel{}, diags
	}
	tags, d := tagAnswerOf(view.tags).forResource(prior.Tags)
	diags.Append(d...)
	md := prior.metadata().read(metadataAnswer{DisplayName: view.displayName, Description: view.description, Tags: tags, Defaults: defaults})

	out := networkModel{

		ID:          types.StringValue(view.id),
		CreateToken: types.StringNull(),
		Region:      prior.Region,
		Project:     prior.Project,
		Timeouts:    prior.Timeouts,
		DisplayName: md.DisplayName,
		Description: md.Description,
		Tags:        md.Tags,
		TagsAll:     md.TagsAll,
		SelfLink:    stringOrNull(view.selfLink),
		uid:         view.uid,
		VPC:         stringOrNull(view.vpc),
		ClusterID:   stringOrNull(view.clusterID),
		Type:        types.StringValue(view.kind),
		State:       types.StringNull(),
	}
	if view.state != "" {
		out.State = types.StringValue(view.state)
	}

	switch {
	case view.evpn != nil:
		e := &networkEVPNModel{
			ServiceType:    types.StringValue(string(view.evpn.Evpn.Type)),
			MTU:            int64OrNull(view.evpn.Mtu),
			DHCPEnabled:    boolOrFalse(view.evpn.DhcpEnabled),
			VlanIDResolved: types.StringNull(),
		}
		if view.evpn.Vlan != nil {
			e.VlanIDResolved = stringOrNull(view.evpn.Vlan.Id)
		}
		e.VlanID = e.VlanIDResolved
		if prior.EVPN != nil {
			e.VlanID = keepConfigured(prior.EVPN.VlanID, e.VlanIDResolved.ValueStringPointer())
		}
		servers, d := stringListOrNull(ctx, view.evpn.DnsServers)
		diags.Append(d...)
		e.DNSServers = servers
		out.EVPN = e

	case view.ib != nil:
		i := &networkIBModel{
			Partition:     stringOrNull(view.ib.Infiniband.Partition),
			PkeyAllocated: stringOrNull(view.ib.Infiniband.Pkey),
			Index0:        boolOrFalse(view.ib.Infiniband.Index0),
			// Null when absent: the fabric's default for an unset value is on.
			IPOverIB: boolOrNull(view.ib.Infiniband.IpOverIb),
		}
		// The nico backend answers the partition's own PKey whatever was asked, so the configured one is kept.
		i.Pkey = types.StringNull()
		if prior.InfiniBand != nil {
			i.Pkey = prior.InfiniBand.Pkey
			if i.Pkey.IsUnknown() {
				i.Pkey = i.PkeyAllocated
			}
		}
		out.InfiniBand = i

	case view.nv != nil:
		nv := &networkNVLinkModel{Partition: types.StringNull()}
		if view.nv.Nvlink != nil {
			nv.Partition = stringOrNull(view.nv.Nvlink.Partition)
		}
		out.NVLink = nv
	}

	return out, diags
}

func listNetworks(ctx context.Context, meta *Meta, target clusterTarget, diags *diag.Diagnostics) ([]k0rdent.Network, bool) {
	return listByOffset(diags, "networks", networkKey, func(offset, limit int32) (page[k0rdent.Network], error) {
		got, err := meta.Client.ListNetworksWithResponse(ctx, target.region, target.project,
			&k0rdent.ListNetworksParams{Offset: &offset, Limit: &limit})
		return listPageFromResponse(got, err, func(payload *k0rdent.NetworkPage) page[k0rdent.Network] {
			return page[k0rdent.Network]{items: payload.Networks, total: payload.TotalCount}
		})
	})
}

func networkKey(n k0rdent.Network) string {
	view, err := networkViewOf(n)
	if err != nil {
		return ""
	}
	return view.id
}
