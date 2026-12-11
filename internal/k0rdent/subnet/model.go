package subnet

import "github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"

type subnetFields k0rdent.Subnet

// Subnet is a subnet together with its prefix length. Fields carried over from
// the wire type hold the identity, CIDR and parent network the API reported.
type Subnet struct {
	subnetFields

	PrefixLength int64 `json:"prefixLength"`
}

type pageFields k0rdent.SubnetPage

// Page is one page of subnets as the server returned it under a single network.
type Page struct {
	pageFields

	Subnets []Subnet `json:"subnets"`
}

// FromWire converts a generated subnet into the shared Subnet with the prefix
// length widened to int64.
func FromWire(s k0rdent.Subnet) Subnet {
	return Subnet{subnetFields: subnetFields(s), PrefixLength: int64(s.PrefixLength)}
}
