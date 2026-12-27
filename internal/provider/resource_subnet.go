package provider

import (
	"context"
	"fmt"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/listvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/boolplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/listplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/network"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/subnet"
)

var (
	_ resource.Resource                 = (*subnetResource)(nil)
	_ resource.ResourceWithConfigure    = (*subnetResource)(nil)
	_ resource.ResourceWithImportState  = (*subnetResource)(nil)
	_ resource.ResourceWithIdentity     = (*subnetResource)(nil)
	_ resource.ResourceWithModifyPlan   = (*subnetResource)(nil)
	_ resource.ResourceWithUpgradeState = (*subnetResource)(nil)
)

func newSubnetResource() resource.Resource {
	r := &subnetResource{}
	r.kind = r.ops
	return r
}

const subnetGatewayInput = "allocate_gateway"

func (r *subnetResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	replaceString := []planmodifier.String{stringplanmodifier.RequiresReplace()}
	const poolChange = "When the pool changes, except when first recording an omitted pool on a cluster-owned subnet"
	const gatewayChange = "a change replaces the subnet when the prior value is known. The platform doesn't return " +
		"`allocate_gateway`. If the provider can't infer it on import, the first apply records " +
		"the configured value without replacing the subnet"
	const excludesChange = "Replaces the subnet when the excluded addresses change."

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
		"Subnet name. Omit it to generate an ID from `tf-` and 16 hex digits. With `create_token`, the same token and "+
			"scope generate the same ID on a retry under the same `network`. Without it, each create uses a new random ID.",
		map[string]schema.Attribute{
			onCreateTimeoutAttribute: onCreateTimeoutSchemaAttributeFor("subnet"),
			createTokenAttribute:     durableCreateTokenAttribute(nameSubnet, false),
			nameNetwork: schema.StringAttribute{
				Required: true,
				MarkdownDescription: "Id of the parent `" + ResourceName(networkResourceSuffix) +
					"`. A subnet cannot move between networks.",
				PlanModifiers: replaceString,
				Validators:    []validator.String{urlSafeIdentifier},
			},
			nameAddressPool: schema.StringAttribute{
				Required: true,
				MarkdownDescription: "Path of the regional AddressPool the CIDR is allocated from. Use the `self_link` of the `" +
					ResourceName(addressPoolDataSourceSuffix) + "` or `" + ResourceName(addressPoolsDataSourceSuffix) + "` data source. " +
					"A new subnet takes `/v1/regions/{region}/networking/address-pools/{id}` or `/v1/regions/{region}/compute/address-pools/{id}`. " +
					"The plan refuses a full URL, a bare ID, a trailing slash, a query and a fragment. " +
					"The pool has to be in the network's region.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplaceIf(replaceSubnetPool, poolChange, poolChange)},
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
			subnetGatewayInput: schema.BoolAttribute{
				Optional: true,
				Computed: true,
				Default:  booldefault.StaticBool(false),
				MarkdownDescription: "Ask the platform to populate `gateway` with the last usable " +
					"host address. Only takes effect when the AddressPool is routable.",
				PlanModifiers: []planmodifier.Bool{boolplanmodifier.RequiresReplaceIf(replaceUnlessUnrecorded, gatewayChange, gatewayChange)},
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
				PlanModifiers: []planmodifier.List{listplanmodifier.UseStateForUnknown(), listplanmodifier.RequiresReplaceIf(replaceExcludeRanges, excludesChange, excludesChange)},
			},
			nameDisplayName: metadataStringAttribute("Human-friendly name. The API has no update for a subnet, so even this can't change in place.", replaceString...),
			nameDescription: metadataStringAttribute(descFreeForm, replaceString...),

			"cidr": computedResourceString("The allocated block, e.g. `10.0.1.0/24`. Chosen by the "+
				"platform from the AddressPool and empty until the subnet is `active`.", keepUnlessChanged().onceSettled(subnetStates.settle)),
			nameGateway: computedResourceString("The resolved gateway address, when `allocate_gateway` was set "+
				"and the pool is routable. Null otherwise.", keepUnlessChanged().onceSettled(subnetStates.settle)),
			nameIPVersion: computedResourceString("IP family of the allocated CIDR. IPv4 only, today.", keepUnlessChanged().onceSettled(subnetStates.settle)),
			nameState:     computedResourceString(descLifecycleState),
			"uid":         uidAttribute(subnetStates.name),
			nameSelfLink:  computedStringUseStateForUnknown("Platform-defined reference to this subnet."),
			nameClusterID: computedStringUseStateForUnknown("UID of the cluster that provisioned this subnet. Present only " +
				"on subnets the cluster lifecycle owns, which cannot be written through this " +
				"resource."),
		})
	declareReplacementGuard(&resp.Schema, subnetTenantState, &resp.Diagnostics)
}

func (r *subnetResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	defer r.names().plan(ctx, req, resp, seenCreate{})
	defer r.meta.guardAdoptionPlan(ctx, req, resp)
	defer guardPlan(ctx, r, subnetTenantState, req, resp)
	modifyScopePlan(ctx, r.meta, req, resp)
	if req.State.Raw.IsNull() && !resp.Plan.Raw.IsNull() {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(nameIPVersion), string(k0rdent.SubnetIpVersionIPV4))...)
	}
	_, derived := planScopedDerivedCreateID(ctx, req, resp, r.meta, subnetResourceSuffix)
	planOneAddress(ctx, req, resp, r.meta, nestedUnder(nameNetwork, subnetResourceSuffix))
	refusePlatformOwned(ctx, nameClusterID, "", nil, req, resp)
	kind := ownedKind{kind: nameSubnet, resourceName: ResourceName(subnetResourceSuffix), attribute: nameClusterID,
		derivedID: derived, requireImport: true}
	refuseOwnedCreate(ctx, r.meta, kind, func(ctx context.Context, target clusterTarget, id string) ownedCreate {
		var network types.String
		if resp.Plan.GetAttribute(ctx, path.Root(nameNetwork), &network).HasError() || network.IsUnknown() {
			return ownedCreate{}
		}
		got, _, _, err := r.reader(target, network.ValueString(), id)(ctx)
		if err != nil || got == nil {
			return ownedCreate{}
		}
		found := ownedCreate{found: true, importID: nestedScopedImportID(target, network.ValueString())(id),
			state: stateString(got.State)}
		if deref(got.ClusterId) != "" {
			found.owner, found.platformOwned = *got.ClusterId, true
		}
		return found
	}, req, resp)
	if resp.Diagnostics.HasError() {
		return
	}
	checkSubnetFitsPool(ctx, r.meta, req, resp)
	if resp.Diagnostics.HasError() {
		return
	}
	if req.State.Raw.IsNull() && !resp.Plan.Raw.IsNull() {
		planNewSubnet(ctx, req, resp)
	}
	planResume(ctx, req, resp)
	planSettledState(ctx, subnetStates.settle, req, resp)
}

func planNewSubnet(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(nameClusterID), types.StringNull())...)
	if req.Config.Schema != nil && !req.Config.Raw.IsNull() {
		var exclusions types.List
		resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root(nameExcludeRanges), &exclusions)...)
		if exclusions.IsNull() {
			resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(nameExcludeRanges), types.ListNull(types.StringType))...)
		}
	}
	var allocate types.Bool
	resp.Diagnostics.Append(resp.Plan.GetAttribute(ctx, path.Root(subnetGatewayInput), &allocate)...)
	if !allocate.IsUnknown() && !allocate.IsNull() && !allocate.ValueBool() {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(nameGateway), types.StringNull())...)
	}
}

func (r *subnetResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	r.ops().runCreate(ctx, req, resp, r.createScoped)
}

func (r *subnetResource) createScoped(ctx context.Context, target clusterTarget, plan subnetModel, req resource.CreateRequest, resp *resource.CreateResponse) {
	configuredRanges := plan.ExcludeRanges
	if req.Config.Schema != nil && !req.Config.Raw.IsNull() {
		resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root(nameExcludeRanges), &configuredRanges)...)
	}
	excludes, diags := optionalStringList(ctx, configuredRanges)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	key, ok := scopedCreateKey(ctx, req.Config, plan.ID, scopedCreateTarget{meta: r.meta, target: target, resourceType: subnetResourceSuffix}, &resp.Diagnostics)
	if !ok {
		return
	}
	networkID := plan.Network.ValueString()
	body := k0rdent.SubnetCreateRequest{
		Id:              &key.id,
		AddressPool:     plan.AddressPool.ValueString(),
		PrefixLength:    int(plan.PrefixLength.ValueInt64()),
		AllocateGateway: optionalBool(plan.AllocateGateway),
		ExcludeRanges:   excludes,
		DisplayName:     optionalString(plan.DisplayName),
		Description:     optionalString(plan.Description),
	}
	importID := nestedScopedImportID(target, networkID)
	held := &heldAnswer[network.Subnet]{}
	create := subnetStates.newCreate(operationCreateSubnet, key, importID)
	create.requireImport = true
	create.send = func(ctx context.Context) createAnswer {
		response, err := managedWrite(ctx, func(ctx context.Context) (network.Response[network.Subnet], error) {
			return r.meta.networkScope().Client.CreateSubnet(ctx, target.region, target.project, networkID, body)
		})
		if subnet.IsScopeMismatch(err) {
			return createAnswer{rejected: err}
		}
		return createAnswerFrom(response, err, func(created *network.Subnet) (string, string) {
			held.answeredWith(created, uidOf(created.Uid), nil)
			return deref(created.Id), uidOf(created.Uid)
		})
	}
	create.lookup = func(ctx context.Context, id string) createLookup {
		return held.lookup(ctx, r.reader(target, networkID, id), func(found *network.Subnet) createLookup {
			return createLookup{uid: uidOf(found.Uid)}
		})
	}
	create.busy = newBusyRetry(create.operation, r.meta.Wait, r.dependencies(target.region, plan.AddressPool.ValueString())...)
	finish := nestedCreateFinish(target, plan, nameNetwork, networkID, func(ctx context.Context, target clusterTarget, network, id string) error {
		return r.waitForSettled(ctx, target, network, id, held)
	}, r.read)
	finish.keepOnTimeout = keepsOnTimeout(plan.OnCreateTimeout)
	finish.held = heldCreateOf(held, subnetStates, func(ctx context.Context, got network.Subnet) (subnetModel, diag.Diagnostics) {
		return heldSubnet(ctx, got, networkID, plan)
	})
	if _, ready := finish.run(ctx, create, createRecordingOf(req, resp)); !ready && !resp.State.Raw.IsNull() {
		// A retained create row cannot report an address family before allocation.
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root(nameIPVersion), types.StringNull())...)
	}
}

func (r *subnetResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	noteHeldSize(ctx, r.meta, tfsdk.Plan(req.State))
	r.ops().Read(ctx, req, resp)
}

func (r *subnetResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	defer preservePlannedValues(ctx, req.Plan, &resp.State, &resp.Diagnostics)
	defer recordUpdatedOwnership(ctx, resp)
	defer recordUpdatedOptIn(ctx, r.meta, req, resp)
	if onlyOptIn(req) {
		return
	}
	r.ops().updateWithoutWrite(ctx, req, resp,
		"The subnet did not finish provisioning", "The subnet did not settle")
}

func replaceSubnetPool(ctx context.Context, req planmodifier.StringRequest, resp *stringplanmodifier.RequiresReplaceIfFuncResponse) {
	resp.RequiresReplace = !sameSubnetPool(ctx, req.State, req.StateValue, req.PlanValue)
}

func replaceUnlessUnrecorded(_ context.Context, req planmodifier.BoolRequest, resp *boolplanmodifier.RequiresReplaceIfFuncResponse) {
	resp.RequiresReplace = !req.StateValue.IsNull()
}

func (r *subnetResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	r.ops().Delete(ctx, req, resp, func(t clusterTarget, at subnetModel) (string, error) {
		return deleteRequestPath(k0rdent.NewDeleteSubnetRequest(deleteRequestOrigin(r.meta.Endpoint), t.region, t.project, at.Network.ValueString(), at.ID.ValueString()))
	}, scopedDelete(func(ctx context.Context, t clusterTarget, at subnetModel) (behavior.Response, error) {
		return managedWrite(ctx, func(ctx context.Context) (behavior.Response, error) {
			return r.meta.networkScope().Client.DeleteSubnet(ctx, t.region, t.project, at.Network.ValueString(), at.ID.ValueString())
		})
	}))
}

func (r *subnetResource) ops() scopedOps[subnetModel, network.Subnet] {
	return scopedOps[subnetModel, network.Subnet]{
		stops:          r.names().stops,
		derivedDeletes: true,
		meta:           r.meta, states: subnetStates, provisioning: "the subnet's CIDR to be allocated", ownedBy: nameClusterID,
		parent: nameNetwork, example: "training-fabric/pods",
		reader: func(t clusterTarget, at subnetModel) stateRead[network.Subnet] {
			return r.reader(t, at.Network.ValueString(), at.ID.ValueString())
		},
		read: func(ctx context.Context, t clusterTarget, at, prior subnetModel) (subnetModel, bool, diag.Diagnostics) {
			return r.read(ctx, t, at.Network.ValueString(), at.ID.ValueString(), prior)
		},
	}
}

func (r *subnetResource) read(ctx context.Context, target clusterTarget, networkID, id string, prior subnetModel) (subnetModel, bool, diag.Diagnostics) {
	got, diags := readObject(ctx, nameSubnet, r.reader(target, networkID, id))
	if got == nil {
		return subnetModel{}, false, diags
	}
	out, d := heldSubnet(ctx, *got, networkID, prior)
	diags.Append(d...)
	if out.AllocateGateway.IsNull() && out.Gateway.ValueString() == "" && r.poolIsRoutable(ctx, target.region, got.AddressPool) {
		out.AllocateGateway = types.BoolValue(false)
	}
	return out, true, diags
}

// heldSubnet projects a subnet reply without read's address pool read, for a
// kept create that sends no request after its wait stops.
func heldSubnet(ctx context.Context, got network.Subnet, networkID string, prior subnetModel) (subnetModel, diag.Diagnostics) {
	out, diags := subnetState(ctx, got, networkID, prior)
	out.settlement = observedSettlement(subnetStates, got)
	out.UID = uidValue(got.Uid)
	return out, diags
}

func (r *subnetResource) poolIsRoutable(ctx context.Context, region string, ref *string) bool {
	poolRegion, id, ok := addressPoolRef(deref(ref), types.StringValue(region))
	if !ok {
		return false
	}
	pool, ok := addressPool(ctx, r.meta, poolRegion, id)
	return ok && pool.Routable
}

func (r *subnetResource) waitForSettled(ctx context.Context, target clusterTarget, networkID, id string, held *heldAnswer[network.Subnet]) error {
	states := subnetStates
	states.settle.missing = stateRule{verdict: keepWaiting}
	return states.awaitSettled(ctx, r.meta.Wait, "the subnet's CIDR to be allocated", held.through(r.reader(target, networkID, id)))
}

func (r *subnetResource) reader(target clusterTarget, networkID, id string) stateRead[network.Subnet] {
	return checkedRead(target, id, func(ctx context.Context) (*network.Subnet, *http.Response, []byte, error) {
		return readJSON200(r.meta.networkScope().Client.GetSubnet(ctx, target.region, target.project, networkID, id))
	})
}

func (r *subnetResource) dependencies(region, pool string) []dependency {
	poolRegion, id, ok := addressPoolRef(pool, types.StringValue(region))
	if !ok {
		return nil
	}
	state := func(p k0rdent.AddressPool) (string, bool) {
		value := stateString(p.State)
		return value, value != ""
	}
	return []dependency{dependsOn(fmt.Sprintf("the AddressPool %q", id), addressPoolReader(r.meta, poolRegion, id), state,
		string(k0rdent.AddressPoolStateCreating), string(k0rdent.AddressPoolStateUpdating))}
}

func (r *subnetResource) names() nameView {
	v := viewNames(nestedUnder(nameNetwork, subnetResourceSuffix), r.meta, subnetStates, func(at plannedID) stateRead[network.Subnet] {
		return r.reader(at.target(), at.parent, at.id)
	}, func(_ plannedID, s *network.Subnet) createLookup {
		return createLookup{token: subnetCreateToken(s), uid: uidOf(s.Uid), state: stateString(s.State),
			owner: deref(s.ClusterId), ownedBy: nameClusterID}
	})
	v.tagged, v.ownedBy = true, nameClusterID
	v.needs, v.unmet = subnetNeeds, r.poolWithoutTheSize
	return comparing(v, subnetStates, comparison[network.Subnet]{refusesSubnetTakeover, subnetTakeoverSettings})
}

func refusesSubnetTakeover(ctx context.Context, p *plannedCreate, _ plannedID, got *network.Subnet) (ds diag.Diagnostics) {
	var failed diag.Diagnostics
	want := decodeModel[subnetModel](ctx, p.plan.Get, &failed)
	ranges := decodeModel[types.List](ctx, func(ctx context.Context, to any) diag.Diagnostics {
		return p.config.GetAttribute(ctx, path.Root(nameExcludeRanges), to)
	}, &failed)
	var excludes *[]string
	if p.decides(ctx, path.Root(nameExcludeRanges)) {
		var d diag.Diagnostics
		excludes, d = optionalStringList(ctx, ranges)
		failed.Append(d...)
	}
	if failed.HasError() {
		p.open = true
		return nil
	}
	refuseDifferentSettings(&ds, nameSubnet, p.decided(ctx, subnetFixedSettings(want, excludes, *got)...)...)
	return ds
}

func subnetTakeoverSettings(_ context.Context, _ plannedID, got *network.Subnet, _ bool) (any, error) {
	return []any{got.AddressPool, got.PrefixLength, got.Gateway, got.ExcludeRanges, got.DisplayName, got.Description}, nil
}

func subnetFixedSettings(plan subnetModel, excludes *[]string, got network.Subnet) []fixedSetting {
	wantRegion, wantPool, wantOK := addressPoolRef(plan.AddressPool.ValueString(), plan.Region)
	region, pool, ok := addressPoolRef(deref(got.AddressPool), plan.Region)
	return []fixedSetting{
		{path.Root(nameAddressPool), plan.AddressPool.ValueString() == deref(got.AddressPool) ||
			wantOK && ok && wantRegion == region && wantPool == pool},
		{path.Root(namePrefixLength), plan.PrefixLength.ValueInt64() == got.PrefixLength},
		{path.Root(subnetGatewayInput), plan.AllocateGateway.ValueBool() || deref(got.Gateway) == ""},
		{path.Root(nameExcludeRanges), excludes == nil || sameAddresses(*excludes, got.ExcludeRanges)},
		{path.Root(nameDisplayName), sameAsConfigured(plan.DisplayName, got.DisplayName)},
		{path.Root(nameDescription), sameAsConfigured(plan.Description, got.Description)},
	}
}

func subnetCreateToken(s *network.Subnet) string {
	if deref(s.ClusterId) != "" {
		return ""
	}
	return createTokenOf(presentMap(s.Tags))
}

// subnetFixedSettings compares every setting a subnet has, because the API
// can't update one. A pool that isn't routable gives no gateway, so only a
// gateway nobody asked for differs.
