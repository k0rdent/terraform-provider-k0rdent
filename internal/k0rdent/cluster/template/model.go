// Package template contains the cluster catalog's checked template models.
package template

import (
	"encoding/json"
	"errors"
	"reflect"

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

// UnmarshalJSON decodes a cluster type and reports k0sConfig type errors at their offset in the full document.
func (t *ClusterType) UnmarshalJSON(data []byte) error {
	type fields ClusterType
	err := json.Unmarshal(data, (*fields)(t))
	mismatch, ok := errors.AsType[*json.UnmarshalTypeError](err)
	if !ok || mismatch.Type != reflect.TypeFor[k0rdent.ControlPlaneK0sConfig]() {
		return err
	}
	// The nested decoder counts bytes from the start of k0sConfig. Ask the
	// standard decoder for the offset in the full response on this error path.
	var shape struct {
		K8s struct {
			ControlPlane struct {
				BootstrapConfig struct {
					K0sConfig *struct{} `json:"k0sConfig"`
				} `json:"bootstrapConfig"`
			} `json:"controlPlane"`
		} `json:"k8s"`
	}
	if shapeErr := json.Unmarshal(data, &shape); shapeErr != nil {
		return shapeErr
	}
	return err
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
