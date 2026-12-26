package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/network"
)

const networkProvisioning = "the network to finish provisioning"

type networkResource struct {
	resourceConfig
	scopedResource[networkModel, networkView]
}

type networkModel struct {
	settlement          createSettlement
	ID                  types.String        `tfsdk:"id"`
	UID                 types.String        `tfsdk:"uid"`
	CreateReceiptDigest types.String        `tfsdk:"create_receipt_digest"`
	CreateTokenDigest   types.String        `tfsdk:"create_token_digest"`
	Region              types.String        `tfsdk:"region"`
	Project             types.String        `tfsdk:"project"`
	CreateToken         types.String        `tfsdk:"create_token"`
	DisplayName         types.String        `tfsdk:"display_name"`
	Description         types.String        `tfsdk:"description"`
	Tags                types.Map           `tfsdk:"tags"`
	TagsAll             types.Map           `tfsdk:"tags_all"`
	EVPN                *networkEVPNModel   `tfsdk:"evpn"`
	InfiniBand          *networkIBModel     `tfsdk:"infiniband"`
	NVLink              *networkNVLinkModel `tfsdk:"nvlink"`
	Type                types.String        `tfsdk:"type"`
	State               types.String        `tfsdk:"state"`
	SelfLink            types.String        `tfsdk:"self_link"`
	VPC                 types.String        `tfsdk:"vpc"`
	ClusterID           types.String        `tfsdk:"cluster_id"`
	Timeouts            timeouts.Value      `tfsdk:"timeouts"`
	OnCreateTimeout     types.String        `tfsdk:"on_create_timeout"`
	AllowReplace        types.Bool          `tfsdk:"allow_replace"`

	createToken string
	receipt     string
}

func (m networkModel) metadata() tenantMetadata {
	return taggedMetadata(m.DisplayName, m.Description, m.Tags, m.TagsAll)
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

const (
	networkSettling     = "the network to settle"
	networkSettleChange = "The network did not settle after the change"
)

func (r *networkResource) waitForNetwork(ctx context.Context, what string, read stateRead[networkView]) error {
	return networkStates.awaitSettled(ctx, r.meta.Wait, what, read)
}

func (r *networkResource) reader(target clusterTarget, id string) stateRead[networkView] {
	return networkReader(r.getNetwork(target, id))
}

func networkReader(get stateRead[network.Network]) stateRead[networkView] {
	return func(ctx context.Context) (*networkView, *http.Response, []byte, error) {
		got, response, body, err := get(ctx)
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
	return checkedRead(target, id, func(ctx context.Context) (*network.Network, *http.Response, []byte, error) {
		return sdkResult(r.meta.networkScope().Client.GetNetwork(ctx, target.region, target.project, id))
	})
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
	settle: networkSettleTable(
		k0rdent.NetworkEVPNStateActive, k0rdent.NetworkEVPNStateCreating, k0rdent.NetworkEVPNStateDeleting,
		k0rdent.NetworkEVPNStateFailed, k0rdent.NetworkEVPNStateUpdating,
	),
	// The contract doesn't promise deleting as soon as a delete is accepted, so earlier states fail provisionally.
	delete: networkDeleteTable(
		failsProvisionally, k0rdent.NetworkEVPNStateActive, k0rdent.NetworkEVPNStateCreating, k0rdent.NetworkEVPNStateDeleting,
		k0rdent.NetworkEVPNStateFailed, k0rdent.NetworkEVPNStateUpdating,
	),
}

type networkView struct{ network.Network }

func knownNetwork(observed network.Network) (networkView, error) {
	if !observed.Known() {
		return networkView{}, networkCatalogError(network.UnknownFabricError(observed.Type))
	}
	return networkView{Network: observed}, nil
}

func leftOut(v attr.Value) bool { return v.IsNull() || v.IsUnknown() }

func networkCatalogError(err error) error {
	if kind, ok := errors.AsType[network.UnknownFabricError](err); ok {
		return fmt.Errorf("the platform reports a network of type %q, which this provider does not recognise. "+
			"Either the landscape is running a newer API than this provider was built against, "+
			"or the value is a typo upstream", string(kind))
	}
	return err
}
