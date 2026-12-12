package provider

import (
	"context"
	"fmt"
	"net/netip"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func addressPool(ctx context.Context, m *Meta, region, id string) (k0rdent.AddressPool, bool) {
	return m.addressPools.get(region+"/"+id, func() (k0rdent.AddressPool, bool) {
		got, err := m.Client.GetAddressPoolWithResponse(ctx, region, id)
		if err != nil || got.JSON200 == nil {
			fields := map[string]any{nameRegion: region, "pool": id}
			if err != nil {
				fields[nameError] = redactDiagnosticText(err.Error())
			}
			tflog.Debug(ctx, "could not read the subnet's address pool", fields)
			return k0rdent.AddressPool{}, false
		}
		return *got.JSON200, true
	})
}

func checkSubnetFitsPool(ctx context.Context, meta *Meta, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if meta == nil || meta.Client == nil || req.Plan.Raw.IsNull() {
		return
	}
	var pool, region types.String
	var length types.Int64
	if resp.Plan.GetAttribute(ctx, path.Root(nameAddressPool), &pool).HasError() ||
		resp.Plan.GetAttribute(ctx, path.Root(namePrefixLength), &length).HasError() ||
		resp.Plan.GetAttribute(ctx, path.Root(nameRegion), &region).HasError() {
		return
	}
	if pool.IsUnknown() || pool.IsNull() || length.IsUnknown() || length.IsNull() {
		return
	}
	if !req.State.Raw.IsNull() {
		var priorPool types.String
		var priorLength types.Int64
		if req.State.GetAttribute(ctx, path.Root(nameAddressPool), &priorPool).HasError() ||
			req.State.GetAttribute(ctx, path.Root(namePrefixLength), &priorLength).HasError() {
			return
		}
		if priorPool.Equal(pool) && priorLength.Equal(length) {
			return
		}
	}
	poolRegion, id, ok := addressPoolRef(pool.ValueString(), region)
	if !ok {
		return
	}
	got, ok := addressPool(ctx, meta, poolRegion, id)
	if !ok {
		return
	}
	resp.Diagnostics.Append(subnetPoolProblems(id, got, length.ValueInt64())...)
}

func addressPoolRef(ref string, region types.String) (string, string, bool) {
	if p, ok := addressPoolRoute.params(ref); ok {
		// A URI's segments arrive unescaped, and both go into a request path.
		if !pathSegment.MatchString(p[nameRegion]) || !pathSegment.MatchString(p["id"]) {
			return "", "", false
		}
		return p[nameRegion], p["id"], true
	}
	if pathSegment.MatchString(ref) && !region.IsUnknown() && region.ValueString() != "" {
		return region.ValueString(), ref, true
	}
	return "", "", false
}

func subnetPoolProblems(id string, pool k0rdent.AddressPool, length int64) diag.Diagnostics {
	var diags diag.Diagnostics
	at := path.Root(namePrefixLength)
	minLen, maxLen := pool.MinPrefixLength, pool.MaxPrefixLength
	if (minLen != nil && length < int64(*minLen)) || (maxLen != nil && length > int64(*maxLen)) {
		diags.AddAttributeError(at, "The subnet's prefix_length is outside its address pool's range",
			redactDiagnosticText(fmt.Sprintf("Address pool %q gives %s, and `prefix_length` is %d. Set "+
				"`prefix_length` %s, or choose an `address_pool` whose range includes /%d.",
				id, poolRange(minLen, maxLen), length, poolRangeAdvice(minLen, maxLen), length)))
		return diags
	}
	largest, ok := largestBlock(pool.Prefixes)
	if ok && length < int64(largest) {
		diags.AddAttributeError(at, "The subnet is larger than any prefix in its address pool",
			redactDiagnosticText(fmt.Sprintf("Address pool %q holds %s, so the largest subnet it can give "+
				"is a /%d, and `prefix_length` is %d. Set `prefix_length` to %d or more, or choose a larger "+
				"`address_pool`.", id, strings.Join(pool.Prefixes, ", "), largest, length, largest)))
	}
	return diags
}

func largestBlock(prefixes []string) (int, bool) {
	best, found := 0, false
	for _, s := range prefixes {
		p, err := netip.ParsePrefix(strings.TrimSpace(s))
		if err != nil {
			continue
		}
		if !found || p.Bits() < best {
			best, found = p.Bits(), true
		}
	}
	return best, found
}

func poolRange(minLen, maxLen *int32) string {
	switch {
	case minLen != nil && maxLen != nil:
		return fmt.Sprintf("subnets from /%d to /%d", *minLen, *maxLen)
	case minLen != nil:
		return fmt.Sprintf("subnets of /%d or smaller", *minLen)
	default:
		return fmt.Sprintf("subnets of /%d or larger", *maxLen)
	}
}

func poolRangeAdvice(minLen, maxLen *int32) string {
	switch {
	case minLen != nil && maxLen != nil:
		return fmt.Sprintf("between %d and %d", *minLen, *maxLen)
	case minLen != nil:
		return fmt.Sprintf("to %d or more", *minLen)
	default:
		return fmt.Sprintf("to %d or less", *maxLen)
	}
}

var addressPoolRoute = routeOf("getAddressPool")
