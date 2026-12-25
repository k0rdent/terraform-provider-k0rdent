package securitygroup

import (
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// NormalizePortRange returns the spelling the API answers for a port or range:
// no leading zeros, and one port for a range with identical bounds. A value
// that isn't a port or range is returned as supplied.
func NormalizePortRange(value string) string {
	low, high, isRange := strings.Cut(value, "-")
	first, err := strconv.ParseUint(low, 10, 16)
	if err != nil {
		return value
	}
	last := first
	if isRange {
		if last, err = strconv.ParseUint(high, 10, 16); err != nil {
			return value
		}
	}
	if first == last {
		return strconv.FormatUint(first, 10)
	}
	return strconv.FormatUint(first, 10) + "-" + strconv.FormatUint(last, 10)
}

// NormalizePrefix returns the spelling the API answers for a CIDR prefix, such
// as 2001:db8::/32 for 2001:DB8:0::/32. A value that isn't a prefix is
// returned as supplied.
func NormalizePrefix(value string) string {
	prefix, err := netip.ParsePrefix(value)
	if err != nil {
		return value
	}
	return prefix.String()
}

// SupportsPortRanges reports whether the protocol accepts a port range instead
// of a single port. Only TCP and UDP do.
func SupportsPortRanges(protocol k0rdent.SecurityGroupRuleProtocol) bool {
	return protocol == k0rdent.SecurityGroupRuleProtocolTcp || protocol == k0rdent.SecurityGroupRuleProtocolUdp
}

// Equal reports whether both directions have the same rules in evaluation
// order. Spellings of a prefix or port range that the API stores as one value
// are equal, and so are an empty name and none.
func (r Rules) Equal(other Rules) bool {
	return slices.EqualFunc(r.Ingress, other.Ingress, equalRule) && slices.EqualFunc(r.Egress, other.Egress, equalRule)
}

func equalRule(a, b k0rdent.SecurityGroupRule) bool {
	return a.Action == b.Action && a.Protocol == b.Protocol &&
		NormalizePrefix(a.SourcePrefix) == NormalizePrefix(b.SourcePrefix) &&
		NormalizePrefix(a.DestinationPrefix) == NormalizePrefix(b.DestinationPrefix) &&
		nameOf(a) == nameOf(b) &&
		equalPortRange(a.SourcePortRange, b.SourcePortRange) && equalPortRange(a.DestinationPortRange, b.DestinationPortRange)
}

func nameOf(rule k0rdent.SecurityGroupRule) string {
	if rule.Name == nil {
		return ""
	}
	return *rule.Name
}

func equalPortRange(a, b *string) bool {
	return a == b || (a != nil && b != nil && NormalizePortRange(*a) == NormalizePortRange(*b))
}
