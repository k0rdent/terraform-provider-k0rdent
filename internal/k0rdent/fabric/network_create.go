package fabric

import (
	"encoding/json"
	"errors"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// CreateOptions holds the identity and metadata fields shared by every network
// create request. A nil field is left out of the body.
type CreateOptions struct {
	ID, DisplayName, Description *string
	Tags                         *map[string]string
}

// EVPNOptions holds EVPN network settings. DHCPEnabled, MTU, DNSServers, and
// VLAN are left out of the body when nil.
type EVPNOptions struct {
	ServiceType string
	DHCPEnabled *bool
	MTU         *int64
	DNSServers  *[]string
	VLAN        *VLANOptions
}

// VLANOptions holds the VLAN a network attaches to.
type VLANOptions struct{ ID *string }

// NVLinkOptions holds the NVLink partition of a network.
type NVLinkOptions struct{ Partition *string }

// InfiniBandOptions holds the InfiniBand partition, pkey, and addressing options
// of a network.
type InfiniBandOptions struct {
	Partition, PKey  *string
	Index0, IPOverIB *bool
}

// NetworkCreateRequest holds the create body for one fabric kind. A zero value
// cannot be encoded, so build one with a New create helper.
type NetworkCreateRequest struct {
	body any
}

// NewEVPNCreate selects the generated EVPN request fields and keeps the MTU wide.
func NewEVPNCreate(options CreateOptions, settings EVPNOptions) NetworkCreateRequest {
	wire := k0rdent.NetworkCreateRequestEVPN{
		Id: options.ID, DisplayName: options.DisplayName, Description: options.Description,
		Tags: options.Tags, Type: k0rdent.NetworkCreateRequestEVPNTypeEvpn,
		DhcpEnabled: settings.DHCPEnabled, DnsServers: settings.DNSServers,
	}
	wire.Evpn.Type = k0rdent.NetworkCreateRequestEVPNEvpnType(settings.ServiceType)
	if settings.VLAN != nil {
		wire.Vlan = allocate(wire.Vlan)
		wire.Vlan.Id = settings.VLAN.ID
	}
	type evpnFields k0rdent.NetworkCreateRequestEVPN
	return NetworkCreateRequest{body: struct {
		evpnFields
		MTU *int64 `json:"mtu,omitempty"`
	}{evpnFields(wire), settings.MTU}}
}

// NewInfiniBandCreate builds an InfiniBand network create request.
func NewInfiniBandCreate(options CreateOptions, settings InfiniBandOptions) NetworkCreateRequest {
	wire := k0rdent.NetworkCreateRequestInfiniBand{
		Id: options.ID, DisplayName: options.DisplayName, Description: options.Description,
		Tags: options.Tags, Type: k0rdent.NetworkCreateRequestInfiniBandTypeInfiniband,
	}
	wire.Infiniband.Partition = settings.Partition
	wire.Infiniband.Pkey = settings.PKey
	wire.Infiniband.Index0 = settings.Index0
	wire.Infiniband.IpOverIb = settings.IPOverIB
	return NetworkCreateRequest{body: wire}
}

// NewNVLinkCreate builds an NVLink network create request. A nil settings value
// leaves the NVLink block out of the body.
func NewNVLinkCreate(options CreateOptions, settings *NVLinkOptions) NetworkCreateRequest {
	wire := k0rdent.NetworkCreateRequestNVLink{
		Id: options.ID, DisplayName: options.DisplayName, Description: options.Description,
		Tags: options.Tags, Type: k0rdent.NetworkCreateRequestNVLinkTypeNvlink,
	}
	if settings != nil {
		wire.Nvlink = allocate(wire.Nvlink)
		wire.Nvlink.Partition = settings.Partition
	}
	return NetworkCreateRequest{body: wire}
}

func allocate[T any](_ *T) *T { return new(T) }

// MarshalJSON encodes the selected fabric body. It fails when the request was
// not built by one of the New create helpers.
func (r NetworkCreateRequest) MarshalJSON() ([]byte, error) {
	if r.body == nil {
		return nil, errors.New("a network create request requires a fabric kind")
	}
	return json.Marshal(r.body)
}
