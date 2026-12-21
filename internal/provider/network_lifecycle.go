package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/fabric"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/network"
)

func (r *networkResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	defer guardPlan(ctx, r, networkTenantState, req, resp)
	modifyScopePlan(ctx, r.meta, req, resp)
	planTagsAllOwned(ctx, r.meta, nameNetwork, nameClusterID, "", req, resp)
	refusePlatformOwned(ctx, nameClusterID, "", []string{nameDisplayName, nameDescription, "tags"}, req, resp)
	refuseOwnedCreate(ctx, r.meta, ownedKind{nameNetwork, ResourceName(networkResourceSuffix), nameClusterID},
		func(ctx context.Context, target clusterTarget, id string) (string, string, bool) {
			view, _, _, err := r.reader(target, id)(ctx)
			if err != nil || view == nil || stateString(view.ClusterID) == "" {
				return "", "", false
			}
			return *view.ClusterID, scopedImportID(target)(id), true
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

func networkIdentity(observed *network.Network) networkView {
	view, err := knownNetwork(*observed)
	if err != nil {
		return networkView{}
	}
	return view
}

func (v networkView) createProof(key createKey, id string) string {
	if key.durableToken && (v.ID != id || stateString(v.ClusterID) != "") {
		return ""
	}
	return createTokenOf(v.Tags)
}

func (r *networkResource) patchNetworkMetadata(ctx context.Context, target clusterTarget, prior networkModel,
	private privateState, observedToken string, md metadataFields, diags *diag.Diagnostics) bool {
	id := prior.ID.ValueString()
	if !r.keepNetworkCreateToken(ctx, target, id, private, observedToken, &md, diags) {
		return false
	}
	updated, httpResp, respBody, err := sdkResult(r.meta.networkScope().Client.UpdateNetwork(ctx, target.region, target.project, id,
		k0rdent.NetworkUpdateRequest{DisplayName: md.DisplayName, Description: md.Description, Tags: md.Tags}))
	if updated == nil {
		addAPIError(diags, "update the network", httpResp, respBody, err)
		return false
	}
	// The PATCH leaves a failed network failed, so only a new failure is waited on.
	answer, err := knownNetwork(*updated)
	if err == nil && answer.State == string(k0rdent.NetworkEVPNStateFailed) &&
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
	private privateState, observedToken string, md *metadataFields, diags *diag.Diagnostics) bool {
	if md.Tags == nil {
		return true
	}
	if heldUID(ctx, private) != "" {
		md.Tags = keepCreateToken(md.Tags, observedToken)
		return true
	}
	view := readTagUpdateTarget(ctx, nameNetwork, id, r.reader(target, id), diags)
	if view == nil {
		return false
	}
	md.Tags = keepCreateToken(md.Tags, createTokenOf(view.Tags))
	return true
}

func (m networkModel) scoped() scopedFields {
	return scopedFields{m.Region, m.Project, m.ID.ValueString(), m.uid, m.State, m.Timeouts}
}

func (r *networkResource) read(ctx context.Context, target clusterTarget, id string, prior networkModel) (networkModel, bool, diag.Diagnostics) {
	got, diags := readObject(ctx, nameNetwork, r.getNetwork(target, id))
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
		got, response, body, err := r.getNetwork(target, id)(ctx)
		if got == nil {
			return nil, response, body, err
		}
		view, err := knownNetwork(*got)
		if err != nil {
			return nil, nil, nil, err
		}
		return &view, response, body, nil
	}
}

func (r *networkResource) getNetwork(target clusterTarget, id string) stateRead[network.Network] {
	return func(ctx context.Context) (*network.Network, *http.Response, []byte, error) {
		return sdkResult(r.meta.networkScope().Client.GetNetwork(ctx, target.region, target.project, id))
	}
}

var networkStates = stateKind[networkView]{
	name:     nameNetwork,
	resource: networkResourceSuffix,
	uid:      func(v networkView) string { return uidOf(v.UID) },
	deleting: string(k0rdent.NetworkEVPNStateDeleting),
	// The platform starts a delete only from active or failed, though the contract doesn't say so.
	busy:  []string{string(k0rdent.NetworkEVPNStateCreating), string(k0rdent.NetworkEVPNStateUpdating)},
	state: func(v networkView) (string, bool) { return v.State, v.State != "" },
	detail: func(v networkView) string {
		return stateDetail(v.StateMessage, reasonString(v.StateReason))
	},
	reason: func(v networkView) string { return reasonString(v.StateReason) },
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

type networkView struct{ network.Network }

func networkViewOf(n k0rdent.Network) (networkView, error) {
	observed, err := network.FromWire(n)
	if err != nil {
		return networkView{}, err
	}
	return knownNetwork(observed)
}

func knownNetwork(observed network.Network) (networkView, error) {
	if !observed.Known() {
		return networkView{}, networkCatalogError(network.UnknownFabricError(observed.Type))
	}
	return networkView{Network: observed}, nil
}

func networkCatalogError(err error) error {
	if kind, ok := errors.AsType[network.UnknownFabricError](err); ok {
		return fmt.Errorf("the platform reports a network of type %q, which this provider does not recognise. "+
			"Either the landscape is running a newer API than this provider was built against, "+
			"or the value is a typo upstream", string(kind))
	}
	return err
}

func networkCreateRequest(ctx context.Context, plan networkModel, key createKey, diags *diag.Diagnostics) k0rdent.NetworkCreateRequest {
	md, d := plan.metadata().create(ctx)
	diags.Append(d...)
	if diags.HasError() {
		return k0rdent.NetworkCreateRequest{}
	}
	options := network.CreateOptions{ID: &key.id, DisplayName: md.DisplayName, Description: md.Description, Tags: key.tagged(md.Tags)}
	var build func() (k0rdent.NetworkCreateRequest, error)
	var kind string
	switch {
	case plan.EVPN != nil:
		servers, d := optionalStringList(ctx, plan.EVPN.DNSServers)
		diags.Append(d...)
		if diags.HasError() {
			return k0rdent.NetworkCreateRequest{}
		}
		kind = "EVPN"
		settings := network.EVPNOptions{
			ServiceType: plan.EVPN.ServiceType.ValueString(), DHCPEnabled: optionalBool(plan.EVPN.DHCPEnabled),
			MTU: optionalInt64(plan.EVPN.MTU), DNSServers: servers, VLANID: optionalString(plan.EVPN.VlanID),
		}
		build = func() (k0rdent.NetworkCreateRequest, error) { return network.NewEVPNCreate(options, settings) }
	case plan.InfiniBand != nil:
		kind = "InfiniBand"
		settings := network.InfiniBandOptions{
			Partition: optionalString(plan.InfiniBand.Partition), PKey: optionalString(plan.InfiniBand.Pkey),
			Index0: optionalBool(plan.InfiniBand.Index0), IPOverIB: optionalBool(plan.InfiniBand.IPOverIB),
		}
		build = func() (k0rdent.NetworkCreateRequest, error) { return network.NewInfiniBandCreate(options, settings) }
	case plan.NVLink != nil:
		kind = "NVLink"
		partition := optionalString(plan.NVLink.Partition)
		build = func() (k0rdent.NetworkCreateRequest, error) { return network.NewNVLinkCreate(options, partition) }
	default:
		diags.AddError(
			"A network reached create with no fabric",
			"This is always a bug in the provider: ValidateConfig should have rejected it.",
		)
		return k0rdent.NetworkCreateRequest{}
	}

	body, err := build()
	if err != nil {
		diags.AddError("The "+kind+" network request could not be encoded", err.Error())
	}
	return body
}

type networkStateInput interface {
	k0rdent.Network | network.Network
}

func networkStateFrom[T networkStateInput](ctx context.Context, n T, prior networkModel, defaults defaultTags) (networkModel, diag.Diagnostics) {
	var diags diag.Diagnostics
	var view networkView
	var err error
	switch value := any(n).(type) {
	case k0rdent.Network:
		view, err = networkViewOf(value)
	case network.Network:
		view, err = knownNetwork(value)
	}
	if err != nil {
		diags.AddError("The network could not be read", redactDiagnosticText(err.Error()))
		return networkModel{}, diags
	}
	tags, d := tagAnswerOf(view.Tags).forResource(prior.Tags)
	diags.Append(d...)
	md := prior.metadata().read(metadataAnswer{DisplayName: view.DisplayName, Description: view.Description, Tags: tags, Defaults: defaults})

	out := networkModel{

		ID:          types.StringValue(view.ID),
		CreateToken: types.StringNull(),
		Region:      prior.Region,
		Project:     prior.Project,
		Timeouts:    prior.Timeouts,
		DisplayName: md.DisplayName,
		Description: md.Description,
		Tags:        md.Tags,
		TagsAll:     md.TagsAll,
		SelfLink:    stringOrNull(view.SelfLink),
		uid:         uidOf(view.UID),
		createToken: createTokenOf(view.Tags),
		VPC:         stringOrNull(view.VPC),
		ClusterID:   stringOrNull(view.ClusterID),
		Type:        types.StringValue(view.Type),
		State:       types.StringNull(),
	}
	if view.State != "" {
		out.State = types.StringValue(view.State)
	}

	evpn, isEVPN := view.AsEVPN()
	ib, isInfiniBand := view.AsInfiniBand()
	nvlink, isNVLink := view.AsNVLink()
	switch {
	case isEVPN:
		e := &networkEVPNModel{
			ServiceType:    types.StringValue(string(evpn.Evpn.Type)),
			MTU:            int64OrNull(evpn.Mtu),
			DHCPEnabled:    boolOrFalse(evpn.DhcpEnabled),
			VlanIDResolved: types.StringNull(),
		}
		if evpn.Vlan != nil {
			e.VlanIDResolved = stringOrNull(evpn.Vlan.Id)
		}
		e.VlanID = e.VlanIDResolved
		if prior.EVPN != nil {
			e.VlanID = keepConfigured(prior.EVPN.VlanID, e.VlanIDResolved.ValueStringPointer())
		}
		servers, d := stringListOrNull(ctx, evpn.DnsServers)
		diags.Append(d...)
		e.DNSServers = servers
		out.EVPN = e

	case isInfiniBand:
		i := &networkIBModel{
			Partition:     stringOrNull(ib.Infiniband.Partition),
			PkeyAllocated: stringOrNull(ib.Infiniband.Pkey),
			Index0:        boolOrFalse(ib.Infiniband.Index0),
			// Null when absent: the fabric's default for an unset value is on.
			IPOverIB: boolOrNull(ib.Infiniband.IpOverIb),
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

	case isNVLink:
		nv := &networkNVLinkModel{Partition: types.StringNull()}
		if nvlink.Nvlink != nil {
			nv.Partition = stringOrNull(nvlink.Nvlink.Partition)
		}
		out.NVLink = nv
	}

	return out, diags
}

type catalogNetwork = network.CatalogEntry

type networkCatalogScope struct {
	Client network.Catalog
}

func listNetworks(ctx context.Context, meta *Meta, target clusterTarget, diags *diag.Diagnostics) ([]catalogNetwork, bool) {
	scope := networkCatalogScope{Client: network.Catalog{Client: meta.networkScope().Client}}
	read := network.CatalogReader(func(ctx context.Context, params *k0rdent.ListNetworksParams) (fabric.InventoryPage[network.CatalogEntry], error) {
		return scope.Client.ListNetworks(ctx, target.region, target.project, params)
	})
	p := cappedPager(OffsetPageLimit)
	rows, stable, err := read.All(ctx, p.size, p.maxPages, 1+offsetRereads)
	return reportOffsetCatalog(diags, "networks", rows, stable, err)
}

const networkProvisioning = "the network to finish provisioning"

type networkScope struct {
	Client network.Client
}

func (m *Meta) networkScope() networkScope {
	return networkScope{Client: network.FromClient(m.Client.ClientInterface, behavior.RetryPolicy{})}
}

var (
	_ resource.Resource                   = (*networkResource)(nil)
	_ resource.ResourceWithConfigure      = (*networkResource)(nil)
	_ resource.ResourceWithImportState    = (*networkResource)(nil)
	_ resource.ResourceWithIdentity       = (*networkResource)(nil)
	_ resource.ResourceWithModifyPlan     = (*networkResource)(nil)
	_ resource.ResourceWithValidateConfig = (*networkResource)(nil)
	_ resource.ResourceWithUpgradeState   = (*networkResource)(nil)
)

type networkResource struct {
	meta *Meta
	scopedResource[networkModel, networkView]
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

	uid         string
	createToken string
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
