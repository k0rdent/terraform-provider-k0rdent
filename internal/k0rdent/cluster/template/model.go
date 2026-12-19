// Package template contains the cluster catalog's checked template models.
package template

import (
	"encoding/json"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

type clusterTypeFields k0rdent.ClusterType

// ClusterType is a checked cluster type template: the generated fields plus a
// decoded network schema and node pools.
type ClusterType struct {
	clusterTypeFields

	NetworkSchema NetworkSchema `json:"networkSchema"`

	NodePools []ClusterTypeNodePool `json:"nodePools"`
}

// K0sVersion returns the k0s version the template installs, or nil when the
// template reports no Kubernetes settings.
func (t ClusterType) K0sVersion() *string {
	if t.K8s == nil {
		return nil
	}
	return &t.K8s.K0sVersion
}

type clusterTypeNodePoolFields k0rdent.ClusterTypeNodePool

// ClusterTypeNodePool is a template node pool with its network attachment
// decoded into provider types.
type ClusterTypeNodePool struct {
	clusterTypeNodePoolFields

	NetworkAttachment NetworkAttachment `json:"networkAttachment"`

	LabelsPresent bool `json:"-"`
	TaintsPresent bool `json:"-"`
}

// UnmarshalJSON distinguishes an explicit null from a field omitted by an older API.
func (p *ClusterTypeNodePool) UnmarshalJSON(data []byte) error {
	type pool ClusterTypeNodePool
	var wire struct {
		*pool
		Labels json.RawMessage `json:"labels"`
		Taints json.RawMessage `json:"taints"`
	}
	wire.pool = (*pool)(p)
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	p.LabelsPresent = len(wire.Labels) > 0
	p.TaintsPresent = len(wire.Taints) > 0
	if p.LabelsPresent {
		if err := json.Unmarshal(wire.Labels, &p.Labels); err != nil {
			return err
		}
	}
	if p.TaintsPresent {
		return json.Unmarshal(wire.Taints, &p.Taints)
	}
	return nil
}

type networkAttachmentFields k0rdent.NetworkAttachment

// NetworkAttachment is the network wiring of a node pool, holding its Ethernet,
// InfiniBand, and NVLink attachments.
type NetworkAttachment struct {
	networkAttachmentFields

	Ethernets   map[string]EthernetAttachment    `json:"ethernets,omitzero"`
	Infinibands *map[string]InfiniBandAttachment `json:"infinibands,omitempty"`
	Nvlinks     *map[string]NVLinkAttachment     `json:"nvlinks,omitempty"`
}

type ethernetAttachmentFields k0rdent.NetworkAttachmentEthernet

// EthernetAttachment is one Ethernet attachment with the routes it installs.
type EthernetAttachment struct {
	ethernetAttachmentFields

	Routes []NetworkAttachmentRoute `json:"routes,omitzero"`
}

// InfiniBandAttachment is one InfiniBand attachment and the network it connects
// to.
type InfiniBandAttachment struct {
	ConnectToNetwork  k0rdent.NetworkSchemaRef                 `json:"connectToNetwork"`
	DeviceInstance    *int64                                   `json:"deviceInstance,omitempty"`
	IsPhysical        *bool                                    `json:"isPhysical,omitempty"`
	MACAddress        *AttachmentMACAddress                    `json:"macAddress,omitempty"`
	Type              *k0rdent.NetworkAttachmentInfinibandType `json:"type,omitempty"`
	VirtualFunctionID *int64                                   `json:"virtualFunctionId,omitempty"`
}

// AttachmentMACAddress is the source of an attachment's MAC address, which is
// currently a node annotation.
type AttachmentMACAddress struct {
	FromAnnotation *k0rdent.NodeMacAddressFromAnnotation `json:"fromAnnotation,omitempty"`
}

type nvlinkAttachmentFields k0rdent.NetworkAttachmentNvlink

// NVLinkAttachment is one NVLink attachment bound to a device instance.
type NVLinkAttachment struct {
	nvlinkAttachmentFields
	DeviceInstance *int64 `json:"deviceInstance,omitempty"`
}
