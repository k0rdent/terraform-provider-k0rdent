// Package network provides a typed view over the generated network models.
package network

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/fabric"
)

// Network is a typed view of a network's common fields with its fabric variant
// kept aside.
type Network struct {
	ID           string               `json:"id"`
	Type         string               `json:"type"`
	DisplayName  *string              `json:"displayName,omitempty"`
	Description  *string              `json:"description,omitempty"`
	Tags         *map[string]string   `json:"tags,omitempty"`
	SelfLink     *string              `json:"selfLink,omitempty"`
	UID          *uuid.UUID           `json:"uid,omitempty"`
	VPC          *string              `json:"vpc,omitempty"`
	ClusterID    *string              `json:"clusterId,omitempty"`
	State        string               `json:"state"`
	StateMessage *string              `json:"stateMessage,omitempty"`
	StateReason  *k0rdent.StateReason `json:"stateReason,omitempty"`
	raw          json.RawMessage
	variant      any
}

// FromWire projects common fields and reads the matching generated variant.
// An unfamiliar fabric kind retains its common fields and original union.
func FromWire(wire k0rdent.Network) (Network, error) {
	body, err := wire.MarshalJSON()
	if err != nil {
		return Network{}, err
	}
	type commonFields Network
	var observed struct {
		commonFields
		fabric.Blocks
	}
	if err = json.Unmarshal(body, &observed); err != nil {
		var field *json.UnmarshalTypeError
		if errors.As(err, &field) && field.Field == "type" {
			return Network{}, fmt.Errorf("the network's `type` could not be read: %w", err)
		}
		return Network{}, err
	}
	if checkErr := observed.CheckExclusive(observed.Type); checkErr != nil {
		return Network{}, checkErr
	}
	view := Network(observed.commonFields)
	view.raw = bytes.Clone(body)
	switch view.Type {
	case string(k0rdent.NetworkEVPNTypeEvpn):
		view.variant, err = wire.AsNetworkEVPN()
	case string(k0rdent.NetworkInfiniBandTypeInfiniband):
		view.variant, err = wire.AsNetworkInfiniBand()
	case string(k0rdent.NetworkNVLinkTypeNvlink):
		view.variant, err = wire.AsNetworkNVLink()
	}
	if err != nil {
		return Network{}, err
	}
	return view, nil
}

// UnmarshalJSON decodes the generated network and leaves the receiver unchanged
// when the read fails.
func (n *Network) UnmarshalJSON(body []byte) error {
	var wire k0rdent.Network
	if err := json.Unmarshal(body, &wire); err != nil {
		return err
	}
	view, err := FromWire(wire)
	if err == nil {
		*n = view
	}
	return err
}

// OriginalJSON returns a copy of the server's representation, including fields
// from an unfamiliar fabric kind.
func (n Network) OriginalJSON() json.RawMessage { return bytes.Clone(n.raw) }

// Known reports whether a recognized fabric variant was read.
func (n Network) Known() bool { return n.variant != nil }

// AsEVPN returns the EVPN settings and whether this network is an EVPN one.
func (n Network) AsEVPN() (k0rdent.NetworkEVPN, bool) {
	value, ok := n.variant.(k0rdent.NetworkEVPN)
	return value, ok
}

// AsInfiniBand returns the InfiniBand settings and whether this network is an
// InfiniBand one.
func (n Network) AsInfiniBand() (k0rdent.NetworkInfiniBand, bool) {
	value, ok := n.variant.(k0rdent.NetworkInfiniBand)
	return value, ok
}

// AsNVLink returns the NVLink settings and whether this network is an NVLink one.
func (n Network) AsNVLink() (k0rdent.NetworkNVLink, bool) {
	value, ok := n.variant.(k0rdent.NetworkNVLink)
	return value, ok
}

// CatalogEntry is one network row, or the error that kept the row unreadable.
type CatalogEntry struct {
	Network
	Err error
}

// UnknownFabricError holds the fabric kind of a network this package could not
// read.
type UnknownFabricError string

// Error names the unrecognized fabric kind.
func (e UnknownFabricError) Error() string {
	return fmt.Sprintf("unknown network fabric %q", string(e))
}

// UnmarshalJSON keeps unreadable entries available to catalog callers.
func (e *CatalogEntry) UnmarshalJSON(data []byte) error {
	var observed Network
	err := json.Unmarshal(data, &observed)
	switch {
	case err != nil:
		*e = CatalogEntry{Err: err}
	case !observed.Known():
		*e = CatalogEntry{Err: UnknownFabricError(observed.Type)}
	default:
		*e = CatalogEntry{Network: observed}
	}
	return nil
}

type pageFields k0rdent.NetworkPage

// Page is one page of typed networks.
type Page struct {
	pageFields

	Networks []Network `json:"networks"`
}
