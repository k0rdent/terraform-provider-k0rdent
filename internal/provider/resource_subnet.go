package provider

import (
	"context"
	"fmt"
	"net/http"
	"net/netip"
	"slices"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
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
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/addresspool"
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

type subnetResource struct {
	meta *Meta
	scopedResource[subnetModel, network.Subnet]
}

type subnetModel struct {
	ID              types.String   `tfsdk:"id"`
	Region          types.String   `tfsdk:"region"`
	Project         types.String   `tfsdk:"project"`
	Network         types.String   `tfsdk:"network"`
	AddressPool     types.String   `tfsdk:"address_pool"`
	PrefixLength    types.Int64    `tfsdk:"prefix_length"`
	AllocateGateway types.Bool     `tfsdk:"allocate_gateway"`
	ExcludeRanges   types.List     `tfsdk:"exclude_ranges"`
	DisplayName     types.String   `tfsdk:"display_name"`
	Description     types.String   `tfsdk:"description"`
	CIDR            types.String   `tfsdk:"cidr"`
	Gateway         types.String   `tfsdk:"gateway"`
	IPVersion       types.String   `tfsdk:"ip_version"`
	State           types.String   `tfsdk:"state"`
	SelfLink        types.String   `tfsdk:"self_link"`
	ClusterID       types.String   `tfsdk:"cluster_id"`
	Timeouts        timeouts.Value `tfsdk:"timeouts"`
	AllowReplace    types.Bool     `tfsdk:"allow_replace"`

	uid string
}

func (m subnetModel) metadata() tenantMetadata {
	return tenantMetadata{
		DisplayName: m.DisplayName,
		Description: m.Description,
	}
}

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

func (r *subnetResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.meta = configureMeta(req.ProviderData, &resp.Diagnostics)
}

func (r *subnetResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	defer guardPlan(ctx, r, subnetTenantState, req, resp)
	modifyScopePlan(ctx, r.meta, req, resp)
	refusePlatformOwned(ctx, nameClusterID, "", nil, req, resp)
	refuseOwnedCreate(ctx, r.meta, ownedKind{nameSubnet, ResourceName(subnetResourceSuffix), nameClusterID},
		func(ctx context.Context, target clusterTarget, id string) (string, string, bool) {
			var network types.String
			if resp.Plan.GetAttribute(ctx, path.Root(nameNetwork), &network).HasError() || network.IsUnknown() {
				return "", "", false
			}
			got, _, _, err := r.reader(target, network.ValueString(), id)(ctx)
			if err != nil || got == nil || deref(got.ClusterId) == "" {
				return "", "", false
			}
			return *got.ClusterId, nestedScopedImportID(target, network.ValueString())(id), true
		}, req, resp)
	if resp.Diagnostics.HasError() {
		return
	}
	checkSubnetFitsPool(ctx, r.meta, req, resp)
	if resp.Diagnostics.HasError() {
		return
	}
	planResume(ctx, req, resp)
	planSettledState(ctx, subnetStates.settle, req, resp)
}

func (r *subnetResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	defer recordOptIn(ctx, req.Plan, &resp.State, &resp.Diagnostics)
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State)
	var plan subnetModel
	ctx, cancel, target, ok := beginScoped(ctx, req.Plan.Get, timeouts.Value.Create, &resp.Diagnostics, r.meta, subnetStates, &plan)
	if !ok {
		return
	}
	defer cancel()

	excludes, diags := optionalStringList(ctx, plan.ExcludeRanges)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	key, ok := checkedCreateKey(plan.ID, true, nameSubnet, &resp.Diagnostics)
	if !ok {
		return
	}
	networkID := plan.Network.ValueString()
	body := k0rdent.SubnetCreateRequest{
		Id:              &key.id,
		Tags:            key.tagged(nil),
		AddressPool:     plan.AddressPool.ValueString(),
		PrefixLength:    int(plan.PrefixLength.ValueInt64()),
		AllocateGateway: optionalBool(plan.AllocateGateway),
		ExcludeRanges:   excludes,
		DisplayName:     optionalString(plan.DisplayName),
		Description:     optionalString(plan.Description),
	}

	create := convergingCreate{
		key: key, kind: nameSubnet, what: "create the subnet", claims: r.meta.claims,
		resourceName: ResourceName(subnetResourceSuffix),
		importID:     nestedScopedImportID(target, networkID),
		send: func(ctx context.Context) createAnswer {
			response, err := r.meta.networkScope().Client.CreateSubnet(ctx, target.region, target.project, networkID, body)
			if subnet.IsScopeMismatch(err) {
				return createAnswer{rejected: err}
			}
			return createAnswerFrom(response, err, func(created *network.Subnet) (string, string) {
				return deref(created.Id), uidOf(created.Uid)
			})
		},
		lookup: func(ctx context.Context, id string) createLookup {
			return lookupCreate(ctx, r.reader(target, networkID, id), func(found *network.Subnet) (string, string) {
				return createTokenOf(presentMap(found.Tags)), uidOf(found.Uid)
			})
		},
		busy: newBusyRetry(operationCreateSubnet, r.meta.Wait, r.dependencies(plan.AddressPool.ValueString())...),
	}
	createFinish[subnetModel]{
		operation: operationCreateSubnet, target: target,
		parentAttr: nameNetwork, parentID: networkID,
		wait: func(ctx context.Context, id string) error {
			return r.waitForSettled(ctx, target, networkID, id)
		},
		read: func(ctx context.Context, id string) (subnetModel, bool, diag.Diagnostics) {
			return r.read(ctx, target, networkID, id, plan)
		},
	}.run(ctx, create, req.Plan, &resp.State, resp.Private, &resp.Diagnostics)
}

func (r *subnetResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	defer recordOptIn(ctx, req.State, &resp.State, &resp.Diagnostics)
	r.ops().Read(ctx, req, resp)
}

func (r *subnetResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State)
	defer recordUpdatedOptIn(ctx, req, resp)
	if onlyOptIn(req) {
		return
	}
	r.ops().updateWithoutWrite(ctx, req, resp, "the subnet's CIDR to be allocated",
		"The subnet did not finish provisioning", "The subnet did not settle")
}

func replaceUnlessUnrecorded(_ context.Context, req planmodifier.BoolRequest, resp *boolplanmodifier.RequiresReplaceIfFuncResponse) {
	resp.RequiresReplace = !req.StateValue.IsNull()
}

func replaceExcludeRanges(ctx context.Context, req planmodifier.ListRequest, resp *listplanmodifier.RequiresReplaceIfFuncResponse) {
	if req.PlanValue.IsUnknown() || req.ConfigValue.IsNull() {
		return
	}
	var plan, state []string
	resp.Diagnostics.Append(req.PlanValue.ElementsAs(ctx, &plan, false)...)
	resp.Diagnostics.Append(req.StateValue.ElementsAs(ctx, &state, false)...)
	resp.RequiresReplace = !sameAddresses(plan, state)
}

func sameAddresses(a, b []string) bool {
	x, okA := addressSet(a)
	y, okB := addressSet(b)
	if !okA || !okB {
		return slices.Equal(a, b)
	}
	return slices.Equal(x, y)
}

type addrRange struct{ lo, hi netip.Addr }

func addressSet(items []string) ([]addrRange, bool) {
	var out []addrRange
	for _, item := range items {
		r, ok := parseAddrRange(item)
		if !ok {
			return nil, false
		}
		out = append(out, r)
	}
	slices.SortFunc(out, func(x, y addrRange) int { return x.lo.Compare(y.lo) })
	return mergeAddrRanges(out), true
}

func parseAddrRange(item string) (addrRange, bool) {
	if lo, hi, ok := strings.Cut(item, "-"); ok {
		first, firstErr := netip.ParseAddr(lo)
		last, lastErr := netip.ParseAddr(hi)
		return addrRange{first, last}, firstErr == nil && lastErr == nil
	}
	if prefix, err := netip.ParsePrefix(item); err == nil {
		prefix = prefix.Masked()
		return addrRange{prefix.Addr(), lastAddr(prefix)}, true
	}
	address, err := netip.ParseAddr(item)
	return addrRange{address, address}, err == nil
}

func mergeAddrRanges(ranges []addrRange) []addrRange {
	var merged []addrRange
	for _, current := range ranges {
		if len(merged) == 0 {
			merged = append(merged, current)
			continue
		}
		prior := &merged[len(merged)-1]
		next := prior.hi.Next()
		if next.IsValid() && next.Compare(current.lo) < 0 {
			merged = append(merged, current)
			continue
		}
		if current.hi.Compare(prior.hi) > 0 {
			prior.hi = current.hi
		}
	}
	return merged
}

func lastAddr(p netip.Prefix) netip.Addr {
	b := p.Addr().AsSlice()
	for i := p.Bits(); i < len(b)*8; i++ {
		b[i/8] |= 1 << (7 - i%8)
	}
	a, _ := netip.AddrFromSlice(b)
	return a
}

func (r *subnetResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	r.ops().Delete(ctx, req, resp, func(t clusterTarget, at subnetModel) (string, error) {
		return deleteRequestPath(k0rdent.NewDeleteSubnetRequest(deleteRequestOrigin(r.meta.Endpoint), t.region, t.project, at.Network.ValueString(), at.ID.ValueString()))
	}, func(t clusterTarget, at subnetModel) func(context.Context) (*http.Response, []byte, error) {
		return func(ctx context.Context) (*http.Response, []byte, error) {
			return sdkHTTPResult(r.meta.networkScope().Client.DeleteSubnet(ctx, t.region, t.project, at.Network.ValueString(), at.ID.ValueString()))
		}
	})
}

func (r *subnetResource) ops() scopedOps[subnetModel, network.Subnet] {
	return scopedOps[subnetModel, network.Subnet]{
		meta: r.meta, states: subnetStates, ownedBy: nameClusterID,
		parent: nameNetwork, example: "training-fabric/pods",
		reader: func(t clusterTarget, at subnetModel) stateRead[network.Subnet] {
			return r.reader(t, at.Network.ValueString(), at.ID.ValueString())
		},
		read: func(ctx context.Context, t clusterTarget, at, prior subnetModel) (subnetModel, bool, diag.Diagnostics) {
			return r.read(ctx, t, at.Network.ValueString(), at.ID.ValueString(), prior)
		},
	}
}

func (m subnetModel) scoped() scopedFields {
	return scopedFields{m.Region, m.Project, m.ID.ValueString(), m.uid, m.State, m.Timeouts}
}

func (r *subnetResource) read(ctx context.Context, target clusterTarget, network, id string, prior subnetModel) (subnetModel, bool, diag.Diagnostics) {
	got, diags := readObject(ctx, nameSubnet, r.reader(target, network, id))
	if got == nil {
		return subnetModel{}, false, diags
	}
	out, d := subnetState(ctx, *got, network, prior)
	diags.Append(d...)
	if out.AllocateGateway.IsNull() && out.Gateway.ValueString() == "" && r.poolIsRoutable(ctx, target.region, got.AddressPool) {
		out.AllocateGateway = types.BoolValue(false)
	}
	out.uid = uidOf(got.Uid)
	return out, true, diags
}

func (r *subnetResource) poolIsRoutable(ctx context.Context, region string, ref *string) bool {
	poolRegion, id, ok := addressPoolRef(deref(ref), types.StringValue(region))
	if !ok {
		return false
	}
	pool, ok := addressPool(ctx, r.meta, poolRegion, id)
	return ok && pool.Routable
}

func (r *subnetResource) waitForSettled(ctx context.Context, target clusterTarget, network, id string) error {
	return subnetStates.awaitSettled(ctx, r.meta.Wait, "the subnet's CIDR to be allocated", r.reader(target, network, id))
}

func (r *subnetResource) reader(target clusterTarget, networkID, id string) stateRead[network.Subnet] {
	return func(ctx context.Context) (*network.Subnet, *http.Response, []byte, error) {
		return readJSON200(r.meta.networkScope().Client.GetSubnet(ctx, target.region, target.project, networkID, id))
	}
}

var subnetStates = stateKind[network.Subnet]{
	name:     nameSubnet,
	resource: subnetResourceSuffix,
	uid:      func(n network.Subnet) string { return uidOf(n.Uid) },
	deleting: string(k0rdent.SubnetStateDeleting),
	busy:     []string{string(k0rdent.SubnetStateCreating)},
	state: func(n network.Subnet) (string, bool) {
		state := stateString(n.State)
		return state, state != ""
	},
	detail: func(n network.Subnet) string {
		return stateDetail(n.StateMessage, reasonString(n.StateReason))
	},
	reason: func(n network.Subnet) string { return reasonString(n.StateReason) },
	settle: stateTable{
		missing: stateRule{verdict: settled},
		states: map[string]stateRule{
			string(k0rdent.SubnetStateActive):   {verdict: settled},
			string(k0rdent.SubnetStateCreating): {verdict: keepWaiting},
			string(k0rdent.SubnetStateDeleting): {verdict: keepWaiting},
			string(k0rdent.SubnetStateFailed):   {verdict: failsTerminally, detail: true},
		},
	},
	delete: stateTable{
		missing: stateRule{verdict: keepWaiting},
		states: map[string]stateRule{
			string(k0rdent.SubnetStateDeleting): {verdict: keepWaiting},
			string(k0rdent.SubnetStateFailed):   {verdict: failsTerminally, detail: true},
			string(k0rdent.SubnetStateActive):   {verdict: failsTerminally, says: afterDelete},
			string(k0rdent.SubnetStateCreating): {verdict: failsTerminally, says: afterDelete},
		},
	},
}

func subnetStateFrom(ctx context.Context, s k0rdent.Subnet, networkID string, prior subnetModel) (subnetModel, diag.Diagnostics) {
	return subnetState(ctx, subnet.FromWire(s), networkID, prior)
}

func subnetState(ctx context.Context, s network.Subnet, networkID string, prior subnetModel) (subnetModel, diag.Diagnostics) {
	var diags diag.Diagnostics
	observed := subnetSummary(s)
	md := prior.metadata().read(metadataAnswer{DisplayName: s.DisplayName, Description: s.Description})
	out := subnetModel{
		ID:              observed.ID,
		Region:          prior.Region,
		Project:         prior.Project,
		Timeouts:        prior.Timeouts,
		Network:         types.StringValue(networkID),
		PrefixLength:    observed.PrefixLength,
		AllocateGateway: prior.AllocateGateway,
		DisplayName:     md.DisplayName,
		Description:     md.Description,
		CIDR:            observed.CIDR,
		Gateway:         observed.Gateway,
		IPVersion:       enumOrNull(s.IpVersion),
		State:           observed.State,
		SelfLink:        observed.SelfLink,
		ClusterID:       observed.ClusterID,
	}

	if prior.AllocateGateway.IsNull() || prior.AllocateGateway.IsUnknown() {
		out.AllocateGateway = types.BoolNull()
		if observed.Gateway.ValueString() != "" {
			out.AllocateGateway = types.BoolValue(true)
		}
	}

	// A cluster-provisioned subnet reads back with no `addressPool`.
	out.AddressPool = keepConfigured(prior.AddressPool, s.AddressPool)

	ranges, d := stringListOrNull(ctx, presentList(s.ExcludeRanges))
	diags.Append(d...)
	out.ExcludeRanges = ranges
	if !prior.ExcludeRanges.IsNull() && !prior.ExcludeRanges.IsUnknown() {
		out.ExcludeRanges = prior.ExcludeRanges
	}

	return out, diags
}

func (r *subnetResource) dependencies(pool string) []dependency {
	p, ok := addresspool.ParseReference(pool)
	if !ok {
		return nil
	}
	state := func(p k0rdent.AddressPool) (string, bool) {
		value := stateString(p.State)
		return value, value != ""
	}
	return []dependency{dependsOn(fmt.Sprintf("the AddressPool %q", p.ID), addressPoolReader(r.meta, p.Region, p.ID), state,
		string(k0rdent.AddressPoolStateCreating), string(k0rdent.AddressPoolStateUpdating))}
}

const excludeRangeForms = "a single IPv4 address (`10.0.0.4`), a CIDR (`10.0.0.0/29`) or an " +
	"inclusive range (`10.0.0.10-10.0.0.20`)"

var excludeRange = stringCheck{
	described: "must be " + excludeRangeForms,
	check: func(raw string) (string, string) {
		r, ok := parseAddrRange(raw)
		if !ok {
			return "Not an exclude range",
				fmt.Sprintf("%q is not an exclude range. Write %s.", raw, excludeRangeForms)
		}
		if r.lo.Is4() != r.hi.Is4() {
			return "Exclude range mixes IP families",
				fmt.Sprintf("%q mixes IPv4 and IPv6. Write an inclusive IPv4 range such as "+
					"`10.0.0.10-10.0.0.20`.", raw)
		}
		if !r.lo.Is4() {
			return "Exclude range is not IPv4",
				fmt.Sprintf("%q uses IPv6, but the platform accepts only IPv4. Write %s.", raw, excludeRangeForms)
		}
		if r.hi.Compare(r.lo) < 0 {
			return "Exclude range runs backwards",
				fmt.Sprintf("%q ends below where it starts, so it excludes no address. Write %q.",
					raw, fmt.Sprintf("%s-%s", r.hi, r.lo))
		}
		return "", ""
	},
}
