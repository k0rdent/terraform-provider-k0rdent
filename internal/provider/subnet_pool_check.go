package provider

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"sync"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// A subnet that can't come out of its pool is refused at plan.
//
// The platform checks a subnet's prefix_length against the pool's
// minPrefixLength and maxPrefixLength at create, which is hours into an apply
// that creates a cluster first. The pool's read answers both bounds, and its
// prefixes say the largest block it could ever give, so a size outside either
// is refused here with the numbers.
//
// The pool doesn't report its free space, so a pool too full for the size
// still fails at create, with INSUFFICIENT_CAPACITY and the guidance in
// error_guidance.go. Nothing here guesses at it.

// addressPoolMemo is each pool as this provider process read it, so a plan
// with many subnets on one pool reads it once. A failed read isn't kept.
type addressPoolMemo struct {
	mu   sync.Mutex
	seen map[string]k0rdent.AddressPool
}

// addressPool reads a pool, once per process, for the plan-time check and for
// a subnet's read. It's false when the read failed or answered no pool.
func (m *Meta) addressPool(ctx context.Context, region, id string) (k0rdent.AddressPool, bool) {
	key := region + "/" + id
	m.addressPools.mu.Lock()
	defer m.addressPools.mu.Unlock()
	if got, ok := m.addressPools.seen[key]; ok {
		return got, true
	}
	got, err := m.Client.GetAddressPoolWithResponse(ctx, region, id)
	if err != nil || got.JSON200 == nil {
		fields := map[string]any{"region": region, "pool": id}
		if err != nil {
			fields["error"] = redactDiagnosticText(err.Error())
		}
		tflog.Debug(ctx, "could not read the subnet's address pool", fields)
		return k0rdent.AddressPool{}, false
	}
	if m.addressPools.seen == nil {
		m.addressPools.seen = map[string]k0rdent.AddressPool{}
	}
	m.addressPools.seen[key] = *got.JSON200
	return *got.JSON200, true
}

// checkSubnetFitsPool refuses a subnet create whose prefix_length its pool
// can't give. A subnet that exists keeps its size whatever the pool says now,
// so only a new one, or one being replaced onto another pool or size, asks.
// It also warns when `allocate_gateway = true` is about to be sent or recorded
// for a pool that isn't routable, where the platform sets no gateway. Any
// value unknown at plan, or a pool that can't be read, is left to the
// platform.
func checkSubnetFitsPool(ctx context.Context, meta *Meta, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if meta == nil || meta.Client == nil || req.Plan.Raw.IsNull() {
		return
	}
	var pool, region types.String
	var length types.Int64
	var gateway types.Bool
	if resp.Plan.GetAttribute(ctx, path.Root("address_pool"), &pool).HasError() ||
		resp.Plan.GetAttribute(ctx, path.Root("prefix_length"), &length).HasError() ||
		resp.Plan.GetAttribute(ctx, path.Root("region"), &region).HasError() ||
		resp.Plan.GetAttribute(ctx, path.Root("allocate_gateway"), &gateway).HasError() {
		return
	}
	if pool.IsUnknown() || pool.IsNull() || length.IsUnknown() || length.IsNull() {
		return
	}
	checkSize, checkGateway := true, gateway.ValueBool()
	if !req.State.Raw.IsNull() {
		var priorPool types.String
		var priorLength types.Int64
		var priorGateway types.Bool
		if req.State.GetAttribute(ctx, path.Root("address_pool"), &priorPool).HasError() ||
			req.State.GetAttribute(ctx, path.Root("prefix_length"), &priorLength).HasError() ||
			req.State.GetAttribute(ctx, path.Root("allocate_gateway"), &priorGateway).HasError() {
			return
		}
		// A subnet a cluster made reports no pool, so an import of one holds
		// none. Its first apply only records the configured pool, which is
		// never sent, so the subnet it already is isn't checked against it.
		checkSize = !priorPool.IsNull() && (!heldPoolKept(priorPool, pool, region) || !priorLength.Equal(length))
		checkGateway = checkGateway && (checkSize || !priorGateway.ValueBool())
	}
	if !checkSize && !checkGateway {
		return
	}
	poolRegion, id, ok := addressPoolRef(pool.ValueString(), region)
	if !ok {
		return
	}
	if checkSize && !region.IsUnknown() && region.ValueString() != "" && poolRegion != region.ValueString() {
		resp.Diagnostics.AddAttributeError(path.Root("address_pool"), "The subnet's address pool is in another region",
			fmt.Sprintf("Address pool %q is in region %q, and the subnet is in %q. The platform allocates a subnet "+
				"only from a pool in its own region. Choose a pool in %q.", id, poolRegion, region.ValueString(),
				region.ValueString()))
		return
	}
	got, ok := meta.addressPool(ctx, poolRegion, id)
	if !ok {
		return
	}
	// Local: decided from the pool's read, which the platform answered.
	if checkSize {
		resp.Diagnostics.Append(subnetPoolProblems(id, got, length.ValueInt64())...)
	}
	if checkGateway && !got.Routable {
		resp.Diagnostics.AddAttributeWarning(path.Root("allocate_gateway"),
			"The subnet's address pool isn't routable",
			redactDiagnosticText(fmt.Sprintf("Address pool %q reports `routable = false`. The API contract "+
				"populates a subnet's `gateway` only when its pool is routable and the create set "+
				"`allocate_gateway`, so expect `gateway` to stay null. Before the subnet is created, leave "+
				"`allocate_gateway` out to stop this warning, or choose a routable `address_pool` if the subnet "+
				"needs a gateway. A subnet that already exists keeps working as it is, so leave its "+
				"configuration alone unless you mean to replace it. The `%s` data source reports which pools "+
				"are routable.",
				id, ResourceName(addressPoolsDataSourceSuffix))))
	}
}

// refuseBareAddressPool refuses an `address_pool` that isn't an address
// pool's URI when the plan creates the subnet or moves it to another pool.
// API v1.3.0 refuses anything else at create (services/compute/internal/
// service/subnet.go, CreateSubnet): a bare pool id or a URI that doesn't parse,
// such as one with a trailing slash, with a 422, and a URI whose id carries a
// query or fragment as a pool by that whole id, which doesn't exist, with a
// 404. A value state already holds, or one an import only records, is never
// sent, so it's left alone: a plan or destroy of a subnet that has it goes
// ahead.
func refuseBareAddressPool(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	var pool, region types.String
	if resp.Plan.GetAttribute(ctx, path.Root("address_pool"), &pool).HasError() ||
		resp.Plan.GetAttribute(ctx, path.Root("region"), &region).HasError() {
		return
	}
	if pool.IsUnknown() || pool.IsNull() || isAddressPoolURI(pool.ValueString()) {
		return
	}
	// Only the bare id state already holds, or a pool an import left
	// unrecorded, is let through: a URI in state is never overwritten by one.
	if !req.State.Raw.IsNull() {
		var prior types.String
		if req.State.GetAttribute(ctx, path.Root("address_pool"), &prior).HasError() ||
			prior.IsNull() || prior.Equal(pool) {
			return
		}
	}
	resp.Diagnostics.AddAttributeError(path.Root("address_pool"), "address_pool isn't an address pool's URI",
		fmt.Sprintf("%q isn't the URI of an address pool, and the platform takes nothing else: it refuses a "+
			"bare pool id when the subnet is created. Use the pool's `self_link`, which the `%s` and `%s` "+
			"data sources report.", pool.ValueString(),
			ResourceName(addressPoolsDataSourceSuffix), ResourceName(addressPoolDataSourceSuffix)))
}

// addressPoolRoutes are the paths API v1.3.0 takes a pool's URI in:
// getAddressPool's, and the deprecated alias under compute/ it still accepts
// (services/compute/internal/service/cluster.go, parseAddressPoolURI).
var addressPoolRoutes = []route{addressPoolRoute, computeAlias(addressPoolRoute)}

// computeAlias is r with its networking segment under compute instead.
func computeAlias(r route) route {
	out := slices.Clone(r)
	for i, segment := range out {
		if segment == "networking" {
			out[i] = "compute"
		}
	}
	return out
}

// isAddressPoolURI reports whether ref is an address pool's URI in either
// form, exactly: the route's path itself, not one that ends in it, and with
// no trailing slash, query or fragment: the API refuses a trailing slash as a
// malformed URI and reads a query or fragment as part of a pool id no pool
// has.
func isAddressPoolURI(ref string) bool {
	for _, r := range addressPoolRoutes {
		p, ok := r.params(ref)
		if !ok || !pathSegment.MatchString(p["region"]) || !pathSegment.MatchString(p["id"]) {
			continue
		}
		filled := make([]string, len(r))
		for i, segment := range r {
			if name, isParam := strings.CutPrefix(segment, "{"); isParam {
				segment = p[strings.TrimSuffix(name, "}")]
			}
			filled[i] = segment
		}
		if ref == "/"+strings.Join(filled, "/") {
			return true
		}
	}
	return false
}

// addressPoolRef is the region and id a subnet's address_pool names: a URI
// the platform gave, in either form, or a bare id in the subnet's own region.
// Either form must be one plain path segment, since a URI's segments arrive
// unescaped.
func addressPoolRef(ref string, region types.String) (string, string, bool) {
	for _, r := range addressPoolRoutes {
		if p, ok := r.params(ref); ok {
			if !pathSegment.MatchString(p["region"]) || !pathSegment.MatchString(p["id"]) {
				return "", "", false
			}
			return p["region"], p["id"], true
		}
	}
	if pathSegment.MatchString(ref) && !region.IsUnknown() && region.ValueString() != "" {
		return region.ValueString(), ref, true
	}
	return "", "", false
}

// heldPoolKept reports whether moving `address_pool` from held, the value
// in state, to planned keeps the subnet on the same pool: either URI form for
// the other, or a bare id an earlier provider left in state for the URI of
// that pool in the subnet's region. A URI in state is never kept by a bare id.
func heldPoolKept(held, planned, region types.String) bool {
	if held.Equal(planned) {
		return true
	}
	if planned.IsNull() || planned.IsUnknown() || !isAddressPoolURI(planned.ValueString()) {
		return false
	}
	return samePool(held, planned, region)
}

// samePool reports whether two address_pool values name the same pool, as
// the two URI forms of one pool do, and as a bare id does a URI of the pool
// by that id in the subnet's region.
func samePool(a, b, region types.String) bool {
	if a.Equal(b) {
		return true
	}
	if a.IsNull() || a.IsUnknown() || b.IsNull() || b.IsUnknown() {
		return false
	}
	ra, ia, okA := addressPoolRef(a.ValueString(), region)
	rb, ib, okB := addressPoolRef(b.ValueString(), region)
	return okA && okB && ra == rb && ia == ib
}

// subnetPoolProblems is what's wrong with asking pool id for a /length,
// against the bounds and prefixes its read reports. A bound the read leaves
// out isn't checked.
func subnetPoolProblems(id string, pool k0rdent.AddressPool, length int64) diag.Diagnostics {
	var diags diag.Diagnostics
	at := path.Root("prefix_length")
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

// largestBlock is the shortest prefix length among a pool's prefixes, the
// largest block it could give. It's false when none parses.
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
