package provider

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/resource/schema/listplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
)

func replaceExcludeRanges(ctx context.Context, req planmodifier.ListRequest, resp *listplanmodifier.RequiresReplaceIfFuncResponse) {
	if req.PlanValue.IsUnknown() || req.ConfigValue.IsNull() {
		return
	}
	var plan, state []string
	resp.Diagnostics.Append(req.PlanValue.ElementsAs(ctx, &plan, false)...)
	resp.Diagnostics.Append(req.StateValue.ElementsAs(ctx, &state, false)...)
	resp.RequiresReplace = !sameAddresses(plan, state)
}

func sameAddresses(a, b []string) bool {
	x, okA := addressSet(a)
	y, okB := addressSet(b)
	if !okA || !okB {
		return slices.Equal(a, b)
	}
	return slices.Equal(x, y)
}

type addrRange struct{ lo, hi netip.Addr }

func addressSet(items []string) ([]addrRange, bool) {
	var out []addrRange
	for _, item := range items {
		r, ok := parseAddrRange(item)
		if !ok {
			return nil, false
		}
		out = append(out, r)
	}
	slices.SortFunc(out, func(x, y addrRange) int { return x.lo.Compare(y.lo) })
	return mergeAddrRanges(out), true
}

func parseAddrRange(item string) (addrRange, bool) {
	if lo, hi, ok := strings.Cut(item, "-"); ok {
		first, firstErr := netip.ParseAddr(lo)
		last, lastErr := netip.ParseAddr(hi)
		return addrRange{first, last}, firstErr == nil && lastErr == nil
	}
	if prefix, err := netip.ParsePrefix(item); err == nil {
		prefix = prefix.Masked()
		return addrRange{prefix.Addr(), lastAddr(prefix)}, true
	}
	address, err := netip.ParseAddr(item)
	return addrRange{address, address}, err == nil
}

func mergeAddrRanges(ranges []addrRange) []addrRange {
	var merged []addrRange
	for _, current := range ranges {
		if len(merged) == 0 {
			merged = append(merged, current)
			continue
		}
		prior := &merged[len(merged)-1]
		next := prior.hi.Next()
		if next.IsValid() && next.Compare(current.lo) < 0 {
			merged = append(merged, current)
			continue
		}
		if current.hi.Compare(prior.hi) > 0 {
			prior.hi = current.hi
		}
	}
	return merged
}

func lastAddr(p netip.Prefix) netip.Addr {
	b := p.Addr().AsSlice()
	for i := p.Bits(); i < len(b)*8; i++ {
		b[i/8] |= 1 << (7 - i%8)
	}
	a, _ := netip.AddrFromSlice(b)
	return a
}

const excludeRangeForms = "a single IPv4 address (`10.0.0.4`), a CIDR (`10.0.0.0/29`) or an " +
	"inclusive range (`10.0.0.10-10.0.0.20`)"

var excludeRange = stringCheck{
	described: "must be " + excludeRangeForms,
	check: func(raw string) (string, string) {
		r, ok := parseAddrRange(raw)
		if !ok {
			return "Not an exclude range",
				fmt.Sprintf("%q is not an exclude range. Write %s.", raw, excludeRangeForms)
		}
		if r.lo.Is4() != r.hi.Is4() {
			return "Exclude range mixes IP families",
				fmt.Sprintf("%q mixes IPv4 and IPv6. Write an inclusive IPv4 range such as "+
					"`10.0.0.10-10.0.0.20`.", raw)
		}
		if !r.lo.Is4() {
			return "Exclude range is not IPv4",
				fmt.Sprintf("%q uses IPv6, but the platform accepts only IPv4. Write %s.", raw, excludeRangeForms)
		}
		if r.hi.Compare(r.lo) < 0 {
			return "Exclude range runs backwards",
				fmt.Sprintf("%q ends below where it starts, so it excludes no address. Write %q.",
					raw, fmt.Sprintf("%s-%s", r.hi, r.lo))
		}
		return "", ""
	},
}
