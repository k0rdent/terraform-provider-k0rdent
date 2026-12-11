package sdk

import (
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster/template"
)

// ClusterType describes a cluster template and its Kubernetes version.
type ClusterType = template.ClusterType

// ClusterTypeNodePool describes a node pool's machine type, default size, and network attachments.
type ClusterTypeNodePool = template.ClusterTypeNodePool

// NetworkAttachment identifies a network interface in a cluster type.
type NetworkAttachment = template.NetworkAttachment

// EthernetAttachment contains the Ethernet settings for a template interface.
type EthernetAttachment = template.EthernetAttachment

// InfiniBandAttachment contains the InfiniBand settings for a template interface.
type InfiniBandAttachment = template.InfiniBandAttachment

// AttachmentMACAddress reads the MAC address recorded in an attachment annotation.
type AttachmentMACAddress = template.AttachmentMACAddress

// NVLinkAttachment contains the NVLink settings for a template interface.
type NVLinkAttachment = template.NVLinkAttachment

// NetworkSchema contains the networks and subnets available to a cluster type.
type NetworkSchema = template.NetworkSchema

// NetworkSchemaNetwork is a template network with a checked fabric variant. Unknown variants remain readable and retain their fields.
type NetworkSchemaNetwork = template.NetworkSchemaNetwork

// NetworkSchemaEVPN configures the EVPN settings of a template network.
type NetworkSchemaEVPN = template.NetworkSchemaEVPN

// NewEVPNTemplateNetwork builds an EVPN schema entry for id and vpc.
func NewEVPNTemplateNetwork(id, vpc k0rdent.NetworkSchemaRef, variant NetworkSchemaEVPN) (NetworkSchemaNetwork, error) {
	return template.NewEVPNTemplateNetwork(id, vpc, variant)
}

// NewInfiniBandTemplateNetwork builds an InfiniBand schema entry for id and vpc.
func NewInfiniBandTemplateNetwork(id, vpc k0rdent.NetworkSchemaRef, variant k0rdent.NetworkSchemaInfiniBand) (NetworkSchemaNetwork, error) {
	return template.NewInfiniBandTemplateNetwork(id, vpc, variant)
}

// NewNVLinkTemplateNetwork builds an NVLink schema entry for id and vpc.
func NewNVLinkTemplateNetwork(id, vpc k0rdent.NetworkSchemaRef, variant k0rdent.NetworkSchemaNVLink) (NetworkSchemaNetwork, error) {
	return template.NewNVLinkTemplateNetwork(id, vpc, variant)
}

// NetworkSchemaSubnet selects either a fixed CIDR or a regional address pool for a template subnet.
type NetworkSchemaSubnet = template.NetworkSchemaSubnet

// FixedSubnetAllocation assigns a literal CIDR prefix to a template subnet.
type FixedSubnetAllocation = template.FixedSubnetAllocation

// PoolSubnetAllocation assigns a regional address pool and prefix length to a template subnet.
type PoolSubnetAllocation = template.PoolSubnetAllocation

// NetworkAttachmentRoute describes a route destination and next hop supported by a template attachment.
type NetworkAttachmentRoute = template.NetworkAttachmentRoute

// RouteDestination identifies the destination side of a template route choice.
type RouteDestination = template.RouteDestination

// RouteNextHop identifies the next-hop side of a template route choice.
type RouteNextHop = template.RouteNextHop

// RouteCIDR is a literal CIDR route value.
type RouteCIDR = template.RouteCIDR

// RouteIPv4Gateway is a literal IPv4 gateway route value.
type RouteIPv4Gateway = template.RouteIPv4Gateway

// RouteSubnetCIDR selects a template subnet's full prefix.
type RouteSubnetCIDR = template.RouteSubnetCIDR

// RouteRailSubnetCIDR selects a rail-scoped prefix from a template subnet.
type RouteRailSubnetCIDR = template.RouteRailSubnetCIDR

// RouteSubnetGateway selects the gateway of a template subnet.
type RouteSubnetGateway = template.RouteSubnetGateway

// UnknownRouteChoice preserves a route choice introduced by a newer server.
type UnknownRouteChoice = template.UnknownRouteChoice

// NewFixedNetworkSchemaSubnet builds a subnet schema entry with a literal CIDR allocation.
func NewFixedNetworkSchemaSubnet(id, network k0rdent.NetworkSchemaRef, allocation FixedSubnetAllocation) (NetworkSchemaSubnet, error) {
	return template.NewFixedNetworkSchemaSubnet(id, network, allocation)
}

// NewPoolNetworkSchemaSubnet builds a subnet schema entry that allocates from a regional address pool.
func NewPoolNetworkSchemaSubnet(id, network k0rdent.NetworkSchemaRef, allocation PoolSubnetAllocation) (NetworkSchemaSubnet, error) {
	return template.NewPoolNetworkSchemaSubnet(id, network, allocation)
}
