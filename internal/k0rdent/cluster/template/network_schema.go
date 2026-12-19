package template

import (
	"encoding/json"
	"errors"
	"net/netip"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/fabric"
)

type networkSchemaFields k0rdent.NetworkSchema

// NetworkSchema is a template's network schema: its networks and subnets.
type NetworkSchema struct {
	networkSchemaFields

	Networks []NetworkSchemaNetwork `json:"networks"`
	Subnets  []NetworkSchemaSubnet  `json:"subnets,omitzero"`
}

// NetworkSchemaNetwork is one template network with its fabric variant decoded
// and any unrecognized fields kept.
type NetworkSchemaNetwork struct {
	ID k0rdent.NetworkSchemaRef `json:"id"`

	VPC k0rdent.NetworkSchemaRef `json:"vpc"`

	Type string `json:"type"`

	choice fabric.Choice
}

type networkSchemaNetworkFields NetworkSchemaNetwork

// UnmarshalJSON decodes a template network, selecting the fabric variant from
// its type. It fails when the settings belong to another fabric or are
// incomplete for the named one.
func (n *NetworkSchemaNetwork) UnmarshalJSON(data []byte) error {
	var wire struct {
		networkSchemaNetworkFields
		fabric.Blocks
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	choice, err := fabric.Decode[networkSchemaNetworkFields, NetworkSchemaEVPN, k0rdent.NetworkSchemaInfiniBand, k0rdent.NetworkSchemaNVLink](
		wire.Type, wire.Blocks, data)
	if err != nil {
		return err
	}
	wire.choice = choice
	*n = NetworkSchemaNetwork(wire.networkSchemaNetworkFields)
	return nil
}

type networkSchemaEVPNFields k0rdent.NetworkSchemaEVPN

// NetworkSchemaEVPN is the generated EVPN layout with a full-width MTU.
type NetworkSchemaEVPN struct {
	networkSchemaEVPNFields
	Mtu *int64 `json:"mtu,omitempty"`
}

// NewEVPNTemplateNetwork builds an EVPN template network. It fails when the
// variant names no EVPN service type or when the ID or VPC is empty.
func NewEVPNTemplateNetwork(id, vpc k0rdent.NetworkSchemaRef, variant NetworkSchemaEVPN) (NetworkSchemaNetwork, error) {
	if variant.Evpn.Type == "" {
		return NetworkSchemaNetwork{}, errors.New("missing EVPN service type")
	}
	variant.Id, variant.Vpc, variant.Type = id, vpc, k0rdent.NetworkSchemaEVPNTypeEvpn
	return newTemplateNetwork(id, vpc, fabric.KindEVPN, variant)
}

// NewInfiniBandTemplateNetwork builds an InfiniBand template network. It fails
// when the ID or VPC is empty.
func NewInfiniBandTemplateNetwork(id, vpc k0rdent.NetworkSchemaRef, variant k0rdent.NetworkSchemaInfiniBand) (NetworkSchemaNetwork, error) {
	variant.Id, variant.Vpc, variant.Type = id, vpc, k0rdent.NetworkSchemaInfiniBandTypeInfiniband
	return newTemplateNetwork(id, vpc, fabric.KindInfiniBand, variant)
}

// NewNVLinkTemplateNetwork builds an NVLink template network. It fails when the
// ID or VPC is empty.
func NewNVLinkTemplateNetwork(id, vpc k0rdent.NetworkSchemaRef, variant k0rdent.NetworkSchemaNVLink) (NetworkSchemaNetwork, error) {
	variant.Id, variant.Vpc, variant.Type = id, vpc, k0rdent.NetworkSchemaNVLinkTypeNvlink
	return newTemplateNetwork(id, vpc, fabric.KindNVLink, variant)
}

func newTemplateNetwork(id, vpc k0rdent.NetworkSchemaRef, kind string, variant any) (NetworkSchemaNetwork, error) {
	if id == "" || vpc == "" {
		return NetworkSchemaNetwork{}, errors.New("a template network requires an ID and a VPC")
	}
	return NetworkSchemaNetwork{ID: id, VPC: vpc, Type: kind, choice: fabric.Choice{Kind: kind, Variant: variant}}, nil
}

// AsEVPN returns the EVPN variant and reports whether this network holds one.
func (n NetworkSchemaNetwork) AsEVPN() (NetworkSchemaEVPN, bool) {
	value, ok := n.choice.Variant.(NetworkSchemaEVPN)
	return value, ok
}

// AsInfiniBand returns the InfiniBand variant and reports whether this network
// holds one.
func (n NetworkSchemaNetwork) AsInfiniBand() (k0rdent.NetworkSchemaInfiniBand, bool) {
	value, ok := n.choice.Variant.(k0rdent.NetworkSchemaInfiniBand)
	return value, ok
}

// AsNVLink returns the NVLink variant and reports whether this network holds one.
func (n NetworkSchemaNetwork) AsNVLink() (k0rdent.NetworkSchemaNVLink, bool) {
	value, ok := n.choice.Variant.(k0rdent.NetworkSchemaNVLink)
	return value, ok
}

// MarshalJSON encodes the network with its fabric variant and keeps fields the
// model does not declare. It fails when the type no longer matches the variant.
func (n NetworkSchemaNetwork) MarshalJSON() ([]byte, error) {
	return fabric.MarshalKind(networkSchemaNetworkFields(n), n.Type, n.choice)
}

// NetworkSchemaSubnet is one template subnet with its allocation, which is
// either a fixed CIDR or an address pool.
type NetworkSchemaSubnet struct {
	ID            k0rdent.NetworkSchemaRef `json:"id"`
	Network       k0rdent.NetworkSchemaRef `json:"network"`
	ExcludeRanges []string                 `json:"excludeRanges,omitzero"`
	choice        fabric.Choice
}

// FixedSubnetAllocation allocates a subnet from a literal IPv4 CIDR.
type FixedSubnetAllocation struct {
	CIDR             string                                       `json:"cidr"`
	AddressAllocator *k0rdent.NetworkSchemaSubnetAddressAllocator `json:"addressAllocator,omitempty"`
}

// PoolSubnetAllocation allocates a subnet from an address pool by prefix length.
type PoolSubnetAllocation struct {
	AddressPool  string `json:"addressPool"`
	PrefixLength int    `json:"prefixLength"`
	Gateway      *bool  `json:"gateway,omitempty"`
}

// NewFixedNetworkSchemaSubnet builds a subnet with a fixed CIDR allocation. It
// fails unless the CIDR is a canonical IPv4 prefix masked to its own length with
// a prefix length of at least 1.
func NewFixedNetworkSchemaSubnet(id, network k0rdent.NetworkSchemaRef, allocation FixedSubnetAllocation) (NetworkSchemaSubnet, error) {
	prefix, err := netip.ParsePrefix(allocation.CIDR)
	if err != nil || !prefix.Addr().Is4() || prefix.Bits() == 0 || prefix != prefix.Masked() {
		return NetworkSchemaSubnet{}, errors.New("fixed subnet allocation requires a canonical IPv4 CIDR with a prefix length from 1 to 32")
	}
	return NetworkSchemaSubnet{ID: id, Network: network, choice: fabric.Choice{Variant: allocation}}, nil
}

// NewPoolNetworkSchemaSubnet builds a subnet with an address pool allocation. It
// fails when the pool is empty or the prefix length is outside 1 to 32.
func NewPoolNetworkSchemaSubnet(id, network k0rdent.NetworkSchemaRef, allocation PoolSubnetAllocation) (NetworkSchemaSubnet, error) {
	if allocation.AddressPool == "" || allocation.PrefixLength < 1 || allocation.PrefixLength > 32 {
		return NetworkSchemaSubnet{}, errors.New("pool subnet allocation requires an address pool and a prefix length from 1 to 32")
	}
	return NetworkSchemaSubnet{ID: id, Network: network, choice: fabric.Choice{Variant: allocation}}, nil
}

// AsFixedCIDR returns the fixed CIDR allocation and reports whether this subnet
// holds one.
func (s NetworkSchemaSubnet) AsFixedCIDR() (FixedSubnetAllocation, bool) {
	value, ok := s.choice.Variant.(FixedSubnetAllocation)
	return value, ok
}

// AsPoolCIDR returns the address pool allocation and reports whether this subnet
// holds one.
func (s NetworkSchemaSubnet) AsPoolCIDR() (PoolSubnetAllocation, bool) {
	value, ok := s.choice.Variant.(PoolSubnetAllocation)
	return value, ok
}

type networkSchemaSubnetFields NetworkSchemaSubnet

// UnmarshalJSON decodes a template subnet, choosing between a fixed and a pool
// allocation and rejecting a mixture of the two. It fails when the subnet has no
// ID or network, or when the allocation fields do not fit either form.
func (s *NetworkSchemaSubnet) UnmarshalJSON(data []byte) error {
	var wire k0rdent.NetworkSchemaSubnet
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	if wire.Id == "" || wire.Network == "" {
		return errors.New("a template subnet requires an ID and a network")
	}
	fields, err := fabric.UnknownFields[networkSchemaSubnetFields](data)
	if err != nil {
		return err
	}
	subnet, err := decodeSubnetAllocation(wire, fields)
	if err != nil {
		return err
	}
	if wire.ExcludeRanges != nil {
		subnet.ExcludeRanges = *wire.ExcludeRanges
	}
	*s = subnet
	return nil
}

func decodeSubnetAllocation(wire k0rdent.NetworkSchemaSubnet, fields map[string]json.RawMessage) (NetworkSchemaSubnet, error) {
	hasPoolFields := fields["addressPool"] != nil || fields["prefixLength"] != nil || fields["gateway"] != nil
	switch {
	case fields["cidr"] != nil:
		if wire.Cidr == nil || hasPoolFields || (fields["addressAllocator"] != nil && wire.AddressAllocator == nil) {
			return NetworkSchemaSubnet{}, errors.New("invalid fixed subnet allocation fields")
		}
		return NewFixedNetworkSchemaSubnet(wire.Id, wire.Network, FixedSubnetAllocation{CIDR: *wire.Cidr, AddressAllocator: wire.AddressAllocator})
	case hasPoolFields || fields["addressAllocator"] != nil:
		return decodePoolSubnetAllocation(wire, fields)
	case len(fields) != 0:
		return NetworkSchemaSubnet{ID: wire.Id, Network: wire.Network, choice: fabric.Choice{Unknown: fields}}, nil
	default:
		return NetworkSchemaSubnet{}, errors.New("missing template subnet allocation")
	}
}

func decodePoolSubnetAllocation(wire k0rdent.NetworkSchemaSubnet, fields map[string]json.RawMessage) (NetworkSchemaSubnet, error) {
	if wire.AddressPool == nil || wire.PrefixLength == nil || fields["addressAllocator"] != nil ||
		(fields["gateway"] != nil && wire.Gateway == nil) {
		return NetworkSchemaSubnet{}, errors.New("invalid pool subnet allocation fields")
	}
	return NewPoolNetworkSchemaSubnet(wire.Id, wire.Network, PoolSubnetAllocation{
		AddressPool: *wire.AddressPool, PrefixLength: *wire.PrefixLength, Gateway: wire.Gateway,
	})
}

// MarshalJSON encodes the subnet with its allocation and keeps fields the model
// does not declare. It fails when the ID, the network, or the allocation is
// missing.
func (s NetworkSchemaSubnet) MarshalJSON() ([]byte, error) {
	if s.ID == "" || s.Network == "" || (s.choice.Variant == nil && len(s.choice.Unknown) == 0) {
		return nil, errors.New("a template subnet requires an ID, a network and an allocation")
	}
	return fabric.Marshal(networkSchemaSubnetFields(s), s.choice)
}
