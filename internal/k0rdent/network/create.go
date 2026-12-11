package network

import (
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/fabric"
)

// CreateOptions carries the fields every fabric's create request shares.
type CreateOptions = fabric.CreateOptions

// EVPNOptions holds the EVPN settings for a create request. A non-nil VLANID is
// sent as the VLAN's ID.
type EVPNOptions struct {
	ServiceType string
	DHCPEnabled *bool
	MTU         *int64
	DNSServers  *[]string
	VLANID      *string
}

// NewEVPNCreate builds an EVPN create request from the shared and EVPN
// settings, returning the encoded request or an encoding error.
func NewEVPNCreate(options CreateOptions, settings EVPNOptions) (k0rdent.NetworkCreateRequest, error) {
	evpn := fabric.EVPNOptions{
		ServiceType: settings.ServiceType, DHCPEnabled: settings.DHCPEnabled, MTU: settings.MTU, DNSServers: settings.DNSServers,
	}
	if settings.VLANID != nil {
		evpn.VLAN = &fabric.VLANOptions{ID: settings.VLANID}
	}
	return encodeCreate(fabric.NewEVPNCreate(options, evpn))
}

// InfiniBandOptions is the fabric package's InfiniBand settings, re-exported
// for network callers.
type InfiniBandOptions = fabric.InfiniBandOptions

// NewInfiniBandCreate builds an InfiniBand create request from the shared and
// fabric settings.
func NewInfiniBandCreate(options CreateOptions, settings InfiniBandOptions) (k0rdent.NetworkCreateRequest, error) {
	return encodeCreate(fabric.NewInfiniBandCreate(options, settings))
}

// NewNVLinkCreate builds an NVLink create request, adding the partition when
// one is given.
func NewNVLinkCreate(options CreateOptions, partition *string) (k0rdent.NetworkCreateRequest, error) {
	var settings *fabric.NVLinkOptions
	if partition != nil {
		settings = &fabric.NVLinkOptions{Partition: partition}
	}
	return encodeCreate(fabric.NewNVLinkCreate(options, settings))
}

func encodeCreate(request fabric.NetworkCreateRequest) (k0rdent.NetworkCreateRequest, error) {
	var result k0rdent.NetworkCreateRequest
	payload, err := request.MarshalJSON()
	if err != nil {
		return result, err
	}
	err = result.UnmarshalJSON(payload)
	return result, err
}
