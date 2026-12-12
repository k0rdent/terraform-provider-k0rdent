package securitygroup

import (
	"slices"
	"strconv"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// NormalizePortRange collapses a range with identical bounds to the single
// port spelling used by the API. It leaves other spellings as supplied.
func NormalizePortRange(value string) string {
	low, high, isRange := strings.Cut(value, "-")
	if !isRange || low != high || len(low) > 5 {
		return value
	}
	if _, err := strconv.ParseUint(low, 10, 16); err != nil {
		return value
	}
	return low
}

// SupportsPortRanges reports whether the protocol accepts a port range instead
// of a single port. Only TCP and UDP do.
func SupportsPortRanges(protocol k0rdent.SecurityGroupRuleProtocol) bool {
	return protocol == k0rdent.SecurityGroupRuleProtocolTcp || protocol == k0rdent.SecurityGroupRuleProtocolUdp
}

// Equal reports whether both directions have the same rules in evaluation
// order. The API treats a repeated port bound and a single port as equivalent.
func (r Rules) Equal(other Rules) bool {
	return slices.EqualFunc(r.Ingress, other.Ingress, equalRule) && slices.EqualFunc(r.Egress, other.Egress, equalRule)
}

func equalRule(a, b k0rdent.SecurityGroupRule) bool {
	return a.Action == b.Action && a.Protocol == b.Protocol &&
		a.SourcePrefix == b.SourcePrefix && a.DestinationPrefix == b.DestinationPrefix &&
		(a.Name == b.Name || (a.Name != nil && b.Name != nil && *a.Name == *b.Name)) &&
		equalPortRange(a.SourcePortRange, b.SourcePortRange) && equalPortRange(a.DestinationPortRange, b.DestinationPortRange)
}

func equalPortRange(a, b *string) bool {
	return a == b || (a != nil && b != nil && NormalizePortRange(*a) == NormalizePortRange(*b))
}
