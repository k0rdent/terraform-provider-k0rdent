package sdk

import (
	"encoding/json"
	"time"

	openapi_types "github.com/oapi-codegen/runtime/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/fabric"
)

// Network is a fabric network. Type can contain a kind introduced by a newer
// server. The typed accessors read known variants, and marshaling preserves the
// fields of an unfamiliar variant.
type Network struct {
	ID string `json:"id"`

	UID *openapi_types.UUID `json:"uid,omitempty"`

	SelfLink *string `json:"selfLink,omitempty"`

	Type string `json:"type"`

	State string `json:"state"`

	StateReason *k0rdent.StateReason `json:"stateReason,omitempty"`

	StateMessage *string `json:"stateMessage,omitempty"`

	StatusReason *string `json:"statusReason,omitempty"`

	Description *string `json:"description,omitempty"`

	DisplayName *string `json:"displayName,omitempty"`

	ClusterID *string `json:"clusterId,omitempty"`

	SchemaEntryID *string `json:"schemaEntryId,omitempty"`

	VPC *string `json:"vpc,omitempty"`

	Subnets []Subnet `json:"subnets,omitzero"`

	Tags map[string]string `json:"tags,omitzero"`

	SystemTags map[string]string `json:"systemTags,omitzero"`

	CreatedAt *time.Time `json:"createdAt,omitempty"`

	UpdatedAt *time.Time `json:"updatedAt,omitempty"`

	choice fabric.Choice
}

// EVPN selects the Ethernet VPN service type for a network create.
type EVPN struct {
	Type string
}

// VLAN requests a VLAN ID for an EVPN network. A nil ID lets the fabric allocate one.
type VLAN struct {
	ID *string
}

// InfiniBand configures the partition, partition key, index, and IP multicast settings for an InfiniBand network.
type InfiniBand struct {
	Index0 *bool

	IPOverIB *bool

	Partition *string

	PKey *string
}

// NVLink selects a regional NVLink partition. A nil partition lets the fabric choose the binding.
type NVLink struct {
	Partition *string
}

// NetworkCreateOptions holds the identity and metadata shared by every network create variant. A nil ID lets the API assign a name.
type NetworkCreateOptions struct {
	ID *string

	Description *string

	DisplayName *string

	Tags map[string]string
}

// NetworkEVPN configures the service, VLAN, MTU, DHCP, and DNS settings of an EVPN create.
type NetworkEVPN struct {
	EVPN EVPN

	VLAN *VLAN

	MTU *int64

	DHCPEnabled *bool

	DNSServers []string
}

// NetworkInfiniBand configures an InfiniBand create.
type NetworkInfiniBand struct {
	InfiniBand InfiniBand
}

// NetworkNVLink configures an NVLink create. A nil NVLink value sends no partition settings.
type NetworkNVLink struct {
	NVLink *NVLink
}

// Network fabric kinds identify the create or observed variant.
const (
	NetworkKindEVPN       = fabric.KindEVPN
	NetworkKindInfiniBand = fabric.KindInfiniBand
	NetworkKindNVLink     = fabric.KindNVLink
)

// NetworkCreateRequest contains common network metadata and one fabric variant. Marshal it to send the matching discriminator and settings.
type NetworkCreateRequest = fabric.NetworkCreateRequest

// NewEVPNNetwork combines common metadata with EVPN settings and preserves an explicit empty DNS server list.
func NewEVPNNetwork(options NetworkCreateOptions, variant NetworkEVPN) NetworkCreateRequest {
	settings := fabric.EVPNOptions{ServiceType: variant.EVPN.Type, DHCPEnabled: variant.DHCPEnabled, MTU: variant.MTU}
	if variant.DNSServers != nil {
		settings.DNSServers = new(variant.DNSServers)
	}
	if variant.VLAN != nil {
		settings.VLAN = &fabric.VLANOptions{ID: variant.VLAN.ID}
	}
	return fabric.NewEVPNCreate(options.createOptions(), settings)
}

// NewInfiniBandNetwork combines common metadata with InfiniBand partition settings.
func NewInfiniBandNetwork(options NetworkCreateOptions, variant NetworkInfiniBand) NetworkCreateRequest {
	return fabric.NewInfiniBandCreate(options.createOptions(), fabric.InfiniBandOptions{
		Partition: variant.InfiniBand.Partition, PKey: variant.InfiniBand.PKey,
		Index0: variant.InfiniBand.Index0, IPOverIB: variant.InfiniBand.IPOverIB,
	})
}

// NewNVLinkNetwork combines common metadata with optional NVLink partition settings.
func NewNVLinkNetwork(options NetworkCreateOptions, variant NetworkNVLink) NetworkCreateRequest {
	var settings *fabric.NVLinkOptions
	if variant.NVLink != nil {
		settings = &fabric.NVLinkOptions{Partition: variant.NVLink.Partition}
	}
	return fabric.NewNVLinkCreate(options.createOptions(), settings)
}

func (options NetworkCreateOptions) createOptions() fabric.CreateOptions {
	wire := fabric.CreateOptions{ID: options.ID, DisplayName: options.DisplayName, Description: options.Description}
	if options.Tags != nil {
		wire.Tags = new(options.Tags)
	}
	return wire
}

type networkFields Network

// UnmarshalJSON decodes the common fields and the variant selected by Type. It preserves an unfamiliar variant for later marshaling.
func (n *Network) UnmarshalJSON(data []byte) error {
	var wire struct {
		networkFields
		fabric.Blocks
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	choice, err := fabric.Decode[networkFields, NetworkEVPNObservation, NetworkInfiniBandObservation, NetworkNVLinkObservation](
		wire.Type, wire.Blocks, data)
	if err != nil {
		return err
	}
	wire.choice = choice
	*n = Network(wire.networkFields)
	return nil
}

type evpnObservationFields k0rdent.NetworkEVPN
type infiniBandObservationFields k0rdent.NetworkInfiniBand
type nvlinkObservationFields k0rdent.NetworkNVLink

// NetworkEVPNObservation is the generated EVPN response with wide MTU and typed subnets.
type NetworkEVPNObservation struct {
	evpnObservationFields
	Mtu     *int64    `json:"mtu,omitempty"`
	Subnets *[]Subnet `json:"subnets,omitempty"`
}

// NetworkInfiniBandObservation is the generated InfiniBand response with typed subnets.
type NetworkInfiniBandObservation struct {
	infiniBandObservationFields
	Subnets *[]Subnet `json:"subnets,omitempty"`
}

// NetworkNVLinkObservation is the generated NVLink response with typed subnets.
type NetworkNVLinkObservation struct {
	nvlinkObservationFields
	Subnets *[]Subnet `json:"subnets,omitempty"`
}

// AsEVPN returns the EVPN settings when the observed network has that variant.
func (n Network) AsEVPN() (NetworkEVPNObservation, bool) {
	v, ok := n.choice.Variant.(NetworkEVPNObservation)
	return v, ok
}

// AsInfiniBand returns the InfiniBand settings when the observed network has that variant.
func (n Network) AsInfiniBand() (NetworkInfiniBandObservation, bool) {
	v, ok := n.choice.Variant.(NetworkInfiniBandObservation)
	return v, ok
}

// AsNVLink returns the NVLink settings when the observed network has that variant.
func (n Network) AsNVLink() (NetworkNVLinkObservation, bool) {
	v, ok := n.choice.Variant.(NetworkNVLinkObservation)
	return v, ok
}

// MarshalJSON encodes checked variant fields and preserves unfamiliar variants.
func (n Network) MarshalJSON() ([]byte, error) {
	return fabric.MarshalKind(networkFields(n), n.Type, n.choice)
}

// NetworkUpdateRequest changes network metadata. A nil Tags pointer leaves tags unchanged, and an empty map clears them.
type NetworkUpdateRequest = k0rdent.NetworkUpdateRequest

// NetworkPage contains one checked page of networks and its pagination metadata.
type NetworkPage fabric.InventoryPage[Network]
