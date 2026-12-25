package provider

import (
	"context"
	"fmt"
	"maps"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func (r *instanceGroupResource) planNamedGroupShrink(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, ids map[string]string) bool {
	receipt, recorded := groupShrinkKey.get(ctx, req.Private)
	if len(ids) == 0 && !recorded {
		return false
	}
	state, target, ok := existingGroupForPoolPlan(ctx, req.State, resp.Plan, r.meta)
	if !ok {
		return false
	}
	var configured types.Map
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root(nameNodePool), &configured)...)
	want := instanceGroupPoolsFrom(ctx, configured, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return false
	}
	release := groupRelease{want: want, ids: ids}
	if recorded && receipt.continueNamedReleasePlan(ctx, req, resp, state, release) {
		return true
	}
	if len(ids) == 0 || configured.IsNull() {
		return false
	}
	if configured.IsUnknown() || len(want) != len(configured.Elements()) {
		resp.Diagnostics.AddAttributeError(path.Root(nameNodePool), "Pool sizes for instance release must be known at plan time",
			"Supply the pool sizes before planning the decrease.")
		return false
	}
	held := deleteIdentity{id: state.ID.ValueString(), uid: state.UID.ValueString()}
	return r.group(target, held).planNewNamedRelease(ctx, resp, release)
}

// groupRelease is the release the configuration asks for: the pool sizes it
// wants, and the instance IDs it names, each with its pool.
type groupRelease struct {
	want map[string]int64
	ids  map[string]string
}

func (c groupShrinkReceipt) continueNamedReleasePlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse,
	state instanceGroupModel, release groupRelease) bool {
	if c.Snapshot.UID == state.UID.ValueString() && maps.Equal(c.Wanted, release.want) && c.selected(release.ids) {
		if sameButOptIn(resp.Plan.Raw, req.State.Raw) {
			resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(nameState), types.StringUnknown())...)
		}
		resp.Diagnostics.AddWarning("Instance group release will be verified", "Instance IDs in the recorded release "+quoteEach(sortedKeys(c.Removed))+".")
		return true
	}
	if c.Stage != scaleReleasePlanned {
		addWaitError(&resp.Diagnostics, "Could not verify the recorded instance release", errGroupScaleChanged)
		return true
	}
	resp.Diagnostics.Append(groupShrinkKey.clear(ctx, resp.Private)...)
	return false
}

func (g heldGroup) planNewNamedRelease(ctx context.Context, resp *resource.ModifyPlanResponse, release groupRelease) bool {
	held := g.held
	current, err := g.r.readGroupForScale(ctx, g.target, held.id)
	if err != nil {
		addWaitError(&resp.Diagnostics, "Could not read the instance group to plan a named release", err)
		return false
	}
	if current == nil {
		resp.Diagnostics.AddError(fmt.Sprintf("The instance group %q is gone", held.id),
			"State holds it, but the platform answers 404 for it, so there are no instances to release. Nothing was sent. "+
				"Run `terraform plan` again without `-refresh=false`. Its refresh drops the row from state and plans a new instance group.")
		return false
	}
	if _, shrinks := retainedPoolChanges(release.want, current.DesiredPoolSizes()); !shrinks {
		return false
	}
	before, settled := observeGroupScale(current)
	if !settled || current.Id != held.id || held.uid == "" || before.UID != held.uid {
		addWaitError(&resp.Diagnostics, "Could not verify the instance group to plan a named release", errGroupScaleChanged)
		return false
	}
	receipt, err := g.planGroupHostRelease(ctx, before, release)
	if err != nil {
		addWaitError(&resp.Diagnostics, "Could not plan the named instance release", err)
		return false
	}
	if len(receipt.Removed) == 0 {
		return false
	}
	if receipt.Expected == nil {
		resp.RequiresReplace.Append(path.Root(nameNodePool))
		return true
	}
	resp.Diagnostics.Append(groupShrinkKey.set(ctx, resp.Private, receipt)...)
	resp.Diagnostics.AddWarning("Instance group will release named hosts", "Instance IDs to release "+quoteEach(sortedKeys(receipt.Removed))+".")
	return true
}

func (g heldGroup) planGroupHostRelease(ctx context.Context, before groupScaleObservation, release groupRelease) (groupShrinkReceipt, error) {
	want := release.want
	hosts, err := g.listGroupHosts(ctx, before)
	if err != nil {
		return groupShrinkReceipt{}, err
	}
	survivors := maps.Clone(hosts)
	receipt := groupShrinkReceipt{Stage: scaleReleasePlanned, Snapshot: before, Wanted: want, Removed: map[string]groupHost{}}
	if selectionErr := selectPresentReleaseHosts(receipt.Removed, hosts, survivors, release.ids); selectionErr != nil {
		return receipt, selectionErr
	}
	if len(receipt.Removed) == 0 {
		return receipt, nil
	}
	if limit := k0rdent.InstanceGroupScaleRequestInstancesToDeleteMaxItems; len(receipt.Removed) > limit {
		return receipt, fmt.Errorf("choose at most %d instances for one shrink", limit)
	}
	releases := groupHostCounts(receipt.Removed)
	for id, count := range releases {
		if size, configured := want[id]; !configured || before.Pools[id].Desired-size < count {
			return receipt, fmt.Errorf("lower the configured size of pool %q by the number of named hosts still present (%d)", id, count)
		}
	}
	// Released IDs cannot cover a remaining decrease in their pool or another pool.
	for id, size := range want {
		if pool, ok := before.Pools[id]; ok && pool.Desired-size > releases[id] {
			return receipt, nil
		}
	}
	receipt.Expected, err = namedShrinkCounts(before, hosts, survivors, want)
	if err != nil {
		return receipt, err
	}
	receipt.SurvivorDigest, err = groupHostDigest(survivors)
	return receipt, err
}

func selectPresentReleaseHosts(removed, hosts, survivors map[string]groupHost, ids map[string]string) error {
	for _, id := range sortedKeys(ids) {
		host, found := hosts[id]
		if !found {
			continue
		}
		if host.Pool != ids[id] {
			return fmt.Errorf("instance %q is in pool %q instead of pool %q", id, host.Pool, ids[id])
		}
		removed[id] = host
		delete(survivors, id)
	}
	return nil
}

const unknownPlannedGroupRelease = "Instance release must be known at plan time"

func plannedGroupRelease(ctx context.Context, config attributeGetter, diags *diag.Diagnostics) map[string]string {
	at := path.Root(nameGroupReleaseInstances)
	var value types.Map
	diags.Append(config.GetAttribute(ctx, at, &value)...)
	ids := map[string]string{}
	if value.IsUnknown() {
		diags.AddAttributeError(at, unknownPlannedGroupRelease, "Supply the pool keys and instance IDs before planning the decrease.")
		return ids
	}
	var pools map[string]types.Set
	diags.Append(value.ElementsAs(ctx, &pools, false)...)
	for _, pool := range sortedKeys(pools) {
		readGroupReleaseIDs(ctx, pools[pool], pool, ids, diags)
	}
	return ids
}

func readGroupReleaseIDs(ctx context.Context, set types.Set, pool string, ids map[string]string, diags *diag.Diagnostics) {
	at := path.Root(nameGroupReleaseInstances).AtMapKey(pool)
	if set.IsUnknown() {
		diags.AddAttributeError(at, unknownPlannedGroupRelease, "Supply the instance IDs before planning the decrease.")
		return
	}
	var selected []types.String
	diags.Append(set.ElementsAs(ctx, &selected, false)...)
	for _, id := range selected {
		switch {
		case id.IsUnknown():
			diags.AddAttributeError(at, unknownPlannedGroupRelease, "Supply the instance IDs before planning the decrease.")
		case !instanceIDPattern.MatchString(id.ValueString()):
			diags.AddAttributeError(at, "Invalid instance ID", "Supply IDs in the form inst- followed by 32 lowercase hexadecimal digits.")
		default:
			if other, exists := ids[id.ValueString()]; exists && other != pool {
				diags.AddAttributeError(at, "Instance release names the same ID in multiple pools", fmt.Sprintf("Instance %q is listed under pools %q and %q.", id.ValueString(), other, pool))
			}
			ids[id.ValueString()] = pool
		}
	}
}
