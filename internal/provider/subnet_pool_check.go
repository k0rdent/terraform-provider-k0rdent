package provider

import (
	"context"
	"fmt"
	"net/http"
	"net/netip"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/addresspool"
)

type addressPoolScope struct{ Client addresspool.Operations }

func (m *Meta) addressPoolScope() addressPoolScope {
	return addressPoolScope{Client: addresspool.Operations{Wire: m.Client.ClientInterface}}
}

func addressPoolReader(meta *Meta, region, id string) stateRead[k0rdent.AddressPool] {
	return func(ctx context.Context) (*k0rdent.AddressPool, *http.Response, []byte, error) {
		pool, answer, err := meta.addressPoolScope().Client.GetAddressPool(ctx, region, id)
		resp, body, err := sdkHTTPResult(answer, err)
		return pool, resp, body, err
	}
}

func addressPool(ctx context.Context, m *Meta, region, id string) (k0rdent.AddressPool, bool) {
	return m.addressPools.get(region+"/"+id, func() (k0rdent.AddressPool, bool) {
		got, _, err := m.addressPoolScope().Client.GetAddressPool(ctx, region, id)
		if err != nil {
			tflog.Debug(ctx, "could not read the subnet's address pool", map[string]any{
				nameRegion: region, "pool": id, nameError: redactDiagnosticText(err.Error()),
			})
			return k0rdent.AddressPool{}, false
		}
		return *got, true
	})
}

func checkSubnetFitsPool(ctx context.Context, meta *Meta, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if meta == nil || meta.Client == nil || req.Plan.Raw.IsNull() {
		return
	}
	pool, region, length, ok := plannedSubnetAllocation(ctx, resp.Plan)
	if !ok {
		return
	}
	if !subnetAllocationChanged(ctx, req.State, pool, length) {
		return
	}
	poolRegion, id, ok := addressPoolRef(pool.ValueString(), region)
	if !ok {
		return
	}
	if subnetRegion := region.ValueString(); subnetRegion != "" && poolRegion != subnetRegion {
		resp.Diagnostics.AddAttributeError(path.Root(nameAddressPool), "The address pool is in another region",
			fmt.Sprintf("The address pool is in %q and the subnet's network is in %q. Choose a pool in the network's region.",
				poolRegion, subnetRegion))
		return
	}
	got, ok := addressPool(ctx, meta, poolRegion, id)
	if !ok {
		return
	}
	resp.Diagnostics.Append(subnetPoolProblems(id, got, length.ValueInt64())...)
}

func plannedSubnetAllocation(ctx context.Context, plan tfsdk.Plan) (types.String, types.String, types.Int64, bool) {
	var pool, region types.String
	var length types.Int64
	if plan.GetAttribute(ctx, path.Root(nameAddressPool), &pool).HasError() ||
		plan.GetAttribute(ctx, path.Root(namePrefixLength), &length).HasError() ||
		plan.GetAttribute(ctx, path.Root(nameRegion), &region).HasError() {
		return pool, region, length, false
	}
	if pool.IsUnknown() || pool.IsNull() || length.IsUnknown() || length.IsNull() {
		return pool, region, length, false
	}
	return pool, region, length, true
}

func subnetAllocationChanged(ctx context.Context, state tfsdk.State, pool types.String, length types.Int64) bool {
	if state.Raw.IsNull() {
		return true
	}
	var priorPool types.String
	var priorLength types.Int64
	if state.GetAttribute(ctx, path.Root(nameAddressPool), &priorPool).HasError() ||
		state.GetAttribute(ctx, path.Root(namePrefixLength), &priorLength).HasError() {
		return false
	}
	return !priorLength.Equal(length) || !sameSubnetPool(ctx, state, priorPool, pool)
}

func sameSubnetPool(ctx context.Context, state tfsdk.State, prior, planned types.String) bool {
	if prior.Equal(planned) {
		return true
	}
	if prior.IsNull() {
		// Cluster-provisioned subnets omit addressPool. The first configured
		// value records it in state without allocating a new subnet.
		_, owned := platformOwner(ctx, nameClusterID, "", state)
		return owned
	}
	var region types.String
	if state.GetAttribute(ctx, path.Root(nameRegion), &region).HasError() {
		return false
	}
	oldRegion, oldID, oldOK := addressPoolRef(prior.ValueString(), region)
	newRegion, newID, newOK := addressPoolRef(planned.ValueString(), region)
	return oldOK && newOK && oldRegion == newRegion && oldID == newID
}

func addressPoolRef(ref string, region types.String) (string, string, bool) {
	// Older state can name the same regional pool under compute.
	ref = strings.Replace(ref, "/compute/address-pools/", "/networking/address-pools/", 1)
	if p, ok := addresspool.ParseReference(ref); ok {
		// A URI's segments arrive unescaped, and both go into a request path.
		if !pathSegment.MatchString(p.Region) || !pathSegment.MatchString(p.ID) {
			return "", "", false
		}
		return p.Region, p.ID, true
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
		gives, advice := poolRange(minLen, maxLen)
		diags.AddAttributeError(at, "The subnet's prefix_length is outside its address pool's range",
			redactDiagnosticText(fmt.Sprintf("Address pool %q gives %s, and `prefix_length` is %d. Set "+
				"`prefix_length` %s, or choose an `address_pool` whose range includes /%d.",
				id, gives, length, advice, length)))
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

// poolRange says which subnet sizes a pool gives, and how to set prefix_length to fit them.
func poolRange(minLen, maxLen *int32) (gives, advice string) {
	switch {
	case minLen != nil && maxLen != nil:
		return fmt.Sprintf("subnets from /%d to /%d", *minLen, *maxLen), fmt.Sprintf("between %d and %d", *minLen, *maxLen)
	case minLen != nil:
		return fmt.Sprintf("subnets of /%d or smaller", *minLen), fmt.Sprintf("to %d or more", *minLen)
	default:
		return fmt.Sprintf("subnets of /%d or larger", *maxLen), fmt.Sprintf("to %d or less", *maxLen)
	}
}
