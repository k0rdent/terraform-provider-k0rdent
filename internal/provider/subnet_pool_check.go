package provider

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"strconv"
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

func addressPoolReader(meta *Meta, region, id string) stateRead[k0rdent.AddressPool] {
	return func(ctx context.Context) (*k0rdent.AddressPool, *http.Response, []byte, error) {
		pool, answer, err := meta.addressPoolScope().Client.GetAddressPool(ctx, region, id)
		resp, body, err := sdkHTTPResult(answer, err)
		return pool, resp, body, err
	}
}

func addressPool(ctx context.Context, m *Meta, region, id string) (k0rdent.AddressPool, error) {
	var failed error
	pool, _ := m.addressPools.get(region+"/"+id, func() (k0rdent.AddressPool, bool) {
		got, _, err := m.addressPoolScope().Client.GetAddressPool(ctx, region, id)
		if err != nil {
			failed = err
			tflog.Debug(ctx, "could not read the subnet's address pool", map[string]any{
				nameRegion: region, "pool": id, nameError: redactDiagnosticText(err.Error()),
			})
			return k0rdent.AddressPool{}, false
		}
		return *got, true
	})
	return pool, failed
}

// platformsSubnetKey tells the second plan of a replacement whose subnet the
// row is. Terraform plans the create without the prior state.
var platformsSubnetKey = privateKey[bool]{"platforms_subnet", "that the platform owns the row's subnet"}

// ofThePlatform identifies a subnet created by a cluster. The tenant can't
// replace the subnet, so report that restriction in
// preference to a pool error.
func ofThePlatform(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) bool {
	if req.State.Raw.IsNull() {
		owned, _ := platformsSubnetKey.get(ctx, req.Private)
		resp.Diagnostics.Append(platformsSubnetKey.clear(ctx, resp.Private)...)
		return owned
	}
	_, owned := platformOwner(ctx, nameClusterID, "", req.State)
	if owned {
		resp.Diagnostics.Append(platformsSubnetKey.set(ctx, resp.Private, true)...)
	}
	return owned
}

// checkSubnetFitsPool refuses a pool that can't give the planned subnet. found
// is set if a subnet already has the name.
func checkSubnetFitsPool(ctx context.Context, meta *Meta, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, found bool) {
	if req.Plan.Raw.IsNull() || ofThePlatform(ctx, req, resp) {
		return
	}
	if !checkSubnetPoolURI(ctx, req, resp, found) || meta == nil || meta.Client == nil {
		return
	}
	pool, region, length, ok := plannedSubnetAllocation(ctx, resp.Plan)
	if !ok {
		warnIfAddingSubnetGateway(ctx, meta, req.State, resp, pool, region)
		return
	}
	if !subnetAllocationChanged(ctx, req.State, pool, length) {
		noteHeldSize(ctx, meta, resp.Plan)
		warnIfAddingSubnetGateway(ctx, meta, req.State, resp, pool, region)
		return
	}
	poolRegion, id, ok := addressPoolRef(pool.ValueString(), region)
	if !ok {
		return
	}
	if subnetRegion := region.ValueString(); subnetRegion != "" && poolRegion != subnetRegion {
		resp.Diagnostics.AddAttributeError(path.Root(nameAddressPool), "The address pool is in another region",
			fmt.Sprintf("The address pool is in %q and the subnet's network is in %q. Choose a pool in the network's region.\n\n"+refusedDestroyAdvice,
				poolRegion, subnetRegion))
		return
	}
	got, err := addressPool(ctx, meta, poolRegion, id)
	if errors.Is(err, k0rdent.ErrNotFound) {
		// Only warn. `terraform destroy` plans the create of a tainted subnet too,
		// and the delete of a replacement refuses by itself (poolWithoutTheSize).
		resp.Diagnostics.AddAttributeWarning(path.Root(nameAddressPool), missingPoolSummary,
			missingPoolDetail(id, poolRegion)+" The platform refuses to create a subnet from a pool it doesn't have, and an apply can make "+
				"other objects, such as the network, before it gets there.")
	}
	if err != nil {
		return
	}
	warnIfSubnetGatewayUnavailable(ctx, resp, id, got)
	problems := subnetPoolProblems(id, got, length.ValueInt64())
	if _, held := meta.caches.heldSizes.Load(subnetNeeds(ctx, resp.Plan)); held && req.State.Raw.IsNull() {
		// The pool supplied this size before, but its limits may have changed.
		// Warn here because `terraform destroy` also runs this plan. The
		// delete phase can still reject the replacement.
		appendAsWarnings(&resp.Diagnostics, explained(problems, "If the pool still can't allocate a subnet of this size at apply, the provider refuses the create or replacement. You can still run `terraform destroy`."))
		return
	}
	resp.Diagnostics.Append(explained(problems, refusedDestroyAdvice)...)
}

func warnIfAddingSubnetGateway(ctx context.Context, meta *Meta, state tfsdk.State, resp *resource.ModifyPlanResponse, pool, region types.String) {
	if !requestsSubnetGateway(ctx, resp.Plan) {
		return
	}
	if !state.Raw.IsNull() {
		var prior types.Bool
		if state.GetAttribute(ctx, path.Root(subnetGatewayInput), &prior).HasError() || prior.ValueBool() {
			return
		}
	}
	poolRegion, id, ok := addressPoolRef(pool.ValueString(), region)
	if !ok {
		return
	}
	if got, err := addressPool(ctx, meta, poolRegion, id); err == nil {
		warnIfSubnetGatewayUnavailable(ctx, resp, id, got)
	}
}

func requestsSubnetGateway(ctx context.Context, plan tfsdk.Plan) bool {
	var allocate types.Bool
	return !plan.GetAttribute(ctx, path.Root(subnetGatewayInput), &allocate).HasError() && allocate.ValueBool()
}

func warnIfSubnetGatewayUnavailable(ctx context.Context, resp *resource.ModifyPlanResponse, id string, pool k0rdent.AddressPool) {
	if !pool.Routable && requestsSubnetGateway(ctx, resp.Plan) {
		resp.Diagnostics.AddAttributeWarning(path.Root(subnetGatewayInput), "The subnet's address pool doesn't allocate gateways",
			redactDiagnosticText(fmt.Sprintf("Address pool %q isn't routable, so the subnet will have no gateway. "+
				"Choose a routable `address_pool` if you need a gateway, or set `allocate_gateway` to `false`.", id)))
	}
}

// subnetNeeds is the pool that a subnet comes from and its size, or "" while
// the plan doesn't know them.
func subnetNeeds(ctx context.Context, plan tfsdk.Plan) string {
	pool, region, length, ok := plannedSubnetAllocation(ctx, plan)
	if !ok {
		return ""
	}
	poolRegion, id, ok := addressPoolRef(pool.ValueString(), region)
	if !ok {
		return ""
	}
	return subnetSizeKey(poolRegion, id, length.ValueInt64())
}

func subnetSizeKey(region, id string, length int64) string {
	return fmt.Sprintf("%s/%s/%d", region, id, length)
}

// unsendablePool starts the needs of a subnet whose pool reference the API
// doesn't take in a create.
const unsendablePool = "invalid:"

const invalidPoolURISummary = "Invalid address_pool URI"

func subnetCreateNeeds(ctx context.Context, plan tfsdk.Plan) string {
	needs := subnetNeeds(ctx, plan)
	if pool, known := knownPlanString(ctx, plan, nameAddressPool); known && needs != "" {
		if _, ok := addresspool.ParseSubnetCreateReference(pool); !ok {
			return unsendablePool + needs
		}
	}
	return needs
}

// noteHeldSize remembers the pool and the size of a subnet in state. Terraform
// plans the create of a replacement without the row.
func noteHeldSize(ctx context.Context, meta *Meta, row tfsdk.Plan) {
	if needs := subnetNeeds(ctx, row); needs != "" && meta != nil {
		meta.caches.heldSizes.Store(needs, struct{}{})
	}
}

// checkHeldSubnetSize rechecks the size that plan may have only warned about.
// Run it before sending a create, after checking for an existing subnet to claim.
func (r *subnetResource) checkHeldSubnetSize(ctx context.Context, target clusterTarget, plan subnetModel) error {
	region, id, ok := addressPoolRef(plan.AddressPool.ValueString(), types.StringValue(target.region))
	if !ok {
		return nil
	}
	length := plan.PrefixLength.ValueInt64()
	if _, held := r.meta.caches.heldSizes.Load(subnetSizeKey(region, id, length)); !held {
		return nil
	}
	if got, _, _, err := addressPoolReader(r.meta, region, id)(ctx); err == nil && got != nil {
		if refusal := refusalOf(subnetPoolProblems(id, *got, length)); !refusal.none() {
			return errors.New(refusal.Detail +
				"\n\nNo subnet create request was sent for this attempt. After changing the size or pool, run `terraform apply` again.")
		}
	}
	return nil
}

// poolWithoutTheSize reads the pool again and refuses a size that it doesn't
// give any more, before a replacement deletes the subnet that has it.
func (r *subnetResource) poolWithoutTheSize(ctx context.Context, _ plannedID, needs string) (createRefusal, error) {
	needs, bare := strings.CutPrefix(needs, unsendablePool)
	if bare {
		return createRefusal{invalidPoolURISummary, poolURIAdvice()}, nil
	}
	parts := strings.Split(needs, "/")
	length, err := strconv.ParseInt(parts[len(parts)-1], 10, 64)
	if err != nil || len(parts) != 3 {
		return createRefusal{}, fmt.Errorf("the plan's record of the address pool is unreadable: %q", needs)
	}
	region, id := parts[0], parts[1]
	got, resp, raw, err := addressPoolReader(r.meta, region, id)(ctx)
	switch {
	case err == nil && got != nil:
		return refusalOf(subnetPoolProblems(id, *got, length)), nil
	case isNotFound(resp, raw):
		return createRefusal{missingPoolSummary, missingPoolDetail(id, region)}, nil
	case statusOf(resp) == http.StatusForbidden:
		return createRefusal{}, nil // The caller may use the pool without reading it.
	}
	return createRefusal{}, cmp.Or(err, answeredWithout(resp, "address pool"))
}

const missingPoolSummary = "The subnet's address pool doesn't exist"

func missingPoolDetail(id, region string) string {
	return fmt.Sprintf("The platform has no address pool %q in region %q. Choose another `address_pool`.", id, region)
}

// checkSubnetPoolURI rejects new references the API won't accept, even if the
// network or prefix length is unknown. An alternate reference to the same pool
// doesn't trigger replacement, so the provider never sends it.
//
// Terraform plans the create of a tainted subnet as if there were no row, also
// for `terraform destroy`. So a create under a name that exists gets a warning,
// and the delete of a replacement refuses instead (poolWithoutTheSize).
func checkSubnetPoolURI(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, found bool) bool {
	at := path.Root(nameAddressPool)
	var pool types.String
	if resp.Plan.GetAttribute(ctx, at, &pool).HasError() || !hasKnownValue(pool) {
		return true
	}
	held := !req.State.Raw.IsNull()
	if held {
		var prior types.String
		if req.State.GetAttribute(ctx, at, &prior).HasError() || prior.IsNull() || sameSubnetPool(ctx, req.State, prior, pool) {
			return true
		}
	}
	if _, ok := addresspool.ParseSubnetCreateReference(pool.ValueString()); ok {
		return true
	}
	switch detail := poolURIAdvice(); {
	case found && !held && heldUID(ctx, req.Private) == "":
		resp.Diagnostics.AddAttributeWarning(at, invalidPoolURISummary, detail+"\n\nA subnet with this ID exists. "+
			"If the subnet is tainted in this state, apply keeps its state entry and refuses replacement before sending a write request. `terraform destroy` still works.")
	default:
		resp.Diagnostics.AddAttributeError(at, invalidPoolURISummary, detail+"\n\n"+refusedDestroyAdvice)
	}
	return false
}

func poolURIAdvice() string {
	return fmt.Sprintf("Use the pool's `self_link` from the `%s` or `%s` data source. "+
		"Use the networking or compute address pool path, which starts with a slash and includes the region and pool ID. "+
		"Omit the scheme, host, trailing slash, query, and fragment.",
		ResourceName(addressPoolDataSourceSuffix), ResourceName(addressPoolsDataSourceSuffix))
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
