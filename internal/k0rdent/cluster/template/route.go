package template

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// NetworkAttachmentRoute is one route in an Ethernet attachment, pairing a
// destination with an optional next hop and metric.
type NetworkAttachmentRoute struct {
	To     RouteDestination `json:"to"`
	Via    RouteNextHop     `json:"via,omitempty"`
	Metric *int64           `json:"metric,omitempty"`
}

// RouteDestination is a CIDR, a subnet reference, or an unknown server variant.
type RouteDestination interface {
	routeDestination()
}

// RouteNextHop is an IPv4 address, a subnet gateway, or an unknown server variant.
type RouteNextHop interface {
	routeNextHop()
}

// RouteCIDR is a literal IPv4 destination prefix.
type RouteCIDR string

// RouteIPv4Gateway is a literal IPv4 next hop address.
type RouteIPv4Gateway string

// RouteSubnetCIDR takes its destination prefix from a named subnet.
type RouteSubnetCIDR struct {
	Subnet k0rdent.NetworkAttachmentSubnetNameRef `json:"cidrFromSubnet"`
}

// RouteRailSubnetCIDR takes its destination prefix from a named rail subnet.
type RouteRailSubnetCIDR struct {
	Subnet k0rdent.NetworkAttachmentSubnetNameRef `json:"cidrFromRailsubnet"`
}

// RouteSubnetGateway takes its next hop from the gateway of a named subnet.
type RouteSubnetGateway struct {
	Subnet k0rdent.NetworkAttachmentSubnetNameRef `json:"gatewayFromSubnet"`
}

// UnknownRouteChoice preserves a destination or next hop from a newer server.
type UnknownRouteChoice struct {
	wire json.RawMessage
}

func (RouteCIDR) routeDestination() {}

func (RouteSubnetCIDR) routeDestination() {}

func (RouteRailSubnetCIDR) routeDestination() {}

func (RouteIPv4Gateway) routeNextHop() {}

func (RouteSubnetGateway) routeNextHop() {}

func (UnknownRouteChoice) routeDestination() {}

func (UnknownRouteChoice) routeNextHop() {}

// MarshalJSON writes the raw JSON preserved for an unrecognized choice.
func (u UnknownRouteChoice) MarshalJSON() ([]byte, error) { return u.wire.MarshalJSON() }

// UnmarshalJSON decodes a route, choosing the destination and next hop variants.
// It fails when a destination is missing or is not a canonical IPv4 prefix, when
// a next hop is not an IPv4 address, when a subnet reference has no name, and
// when a destination names both a subnet and a rail subnet.
func (r *NetworkAttachmentRoute) UnmarshalJSON(body []byte) error {
	var wire struct {
		To     json.RawMessage `json:"to"`
		Via    json.RawMessage `json:"via"`
		Metric *int64          `json:"metric"`
	}
	if err := json.Unmarshal(body, &wire); err != nil {
		return err
	}
	to, err := routeDestinationFromJSON(wire.To)
	if err != nil {
		return fmt.Errorf("route destination: %w", err)
	}
	via, err := routeNextHopFromJSON(wire.Via)
	if err != nil {
		return fmt.Errorf("route next hop: %w", err)
	}
	*r = NetworkAttachmentRoute{To: to, Via: via, Metric: wire.Metric}
	return nil
}

func routeDestinationFromJSON(body json.RawMessage) (RouteDestination, error) {
	if len(body) == 0 || string(body) == "null" {
		return nil, errors.New("missing destination")
	}
	if body[0] == '"' {
		var cidr RouteCIDR
		if err := json.Unmarshal(body, &cidr); err != nil {
			return nil, err
		}
		prefix, err := netip.ParsePrefix(string(cidr))
		if err != nil || !prefix.Addr().Is4() || prefix != prefix.Masked() {
			return nil, errors.New("destination requires a canonical IPv4 CIDR")
		}
		return cidr, nil
	}
	if body[0] != '{' {
		return UnknownRouteChoice{wire: body}, nil
	}
	var object struct {
		Subnet json.RawMessage `json:"cidrFromSubnet"`
		Rail   json.RawMessage `json:"cidrFromRailsubnet"`
	}
	if err := json.Unmarshal(body, &object); err != nil {
		return nil, err
	}
	switch {
	case object.Subnet != nil && object.Rail != nil:
		return nil, errors.New("multiple subnet references")
	case object.Subnet != nil:
		subnet, err := decodeRouteSubnet(object.Subnet)
		return RouteSubnetCIDR{Subnet: subnet}, err
	case object.Rail != nil:
		subnet, err := decodeRouteSubnet(object.Rail)
		return RouteRailSubnetCIDR{Subnet: subnet}, err
	default:
		return UnknownRouteChoice{wire: body}, nil
	}
}

func routeNextHopFromJSON(body json.RawMessage) (RouteNextHop, error) {
	if len(body) == 0 || string(body) == "null" {
		return nil, nil
	}
	if body[0] == '"' {
		var address RouteIPv4Gateway
		if err := json.Unmarshal(body, &address); err != nil {
			return nil, err
		}
		ip, err := netip.ParseAddr(string(address))
		if err != nil || !ip.Is4() {
			return nil, errors.New("next hop requires an IPv4 address")
		}
		return address, nil
	}
	if body[0] != '{' {
		return UnknownRouteChoice{wire: body}, nil
	}
	var object struct {
		Gateway json.RawMessage `json:"gatewayFromSubnet"`
	}
	if err := json.Unmarshal(body, &object); err != nil {
		return nil, err
	}
	if object.Gateway == nil {
		return UnknownRouteChoice{wire: body}, nil
	}
	subnet, err := decodeRouteSubnet(object.Gateway)
	return RouteSubnetGateway{Subnet: subnet}, err
}

func decodeRouteSubnet(body json.RawMessage) (k0rdent.NetworkAttachmentSubnetNameRef, error) {
	var subnet k0rdent.NetworkAttachmentSubnetNameRef
	if err := json.Unmarshal(body, &subnet); err != nil {
		return subnet, err
	}
	if subnet.Name == "" {
		return subnet, errors.New("missing subnet name")
	}
	return subnet, nil
}
