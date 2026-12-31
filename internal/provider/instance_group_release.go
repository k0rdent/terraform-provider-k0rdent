package provider

import (
	"context"
	"errors"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/instancegroup"
)

const nameReleasePlan = "Could not plan the named instance release"

// shrinksPool reports whether a release is consistent with the plan. The pool
// must be absent from state, have a larger size in state, or already have a
// desired count at or below the configured size. An increase in the live host
// count alone doesn't authorize a release.
func shrinksPool(before int64, managed bool, size, desired int64) bool {
	return !managed || before > size || desired <= size
}

// planGroupRelease plans the hosts to release when a pool holds more than its
// configured size. It returns true when it decided the plan for the pools.
func (r *instanceGroupResource) planGroupRelease(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, names map[string]string) bool {
	state, target, ok := existingGroupForPoolPlan(ctx, req, resp.Plan, r.meta)
	busy := priorState(ctx, req.State) == string(k0rdent.InstanceGroupStateUpdating)
	if !ok || (len(names) == 0 && !busy) {
		return false
	}
	var configured types.Map
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root(nameNodePool), &configured)...)
	want := instanceGroupPoolsFrom(ctx, configured, &resp.Diagnostics)
	if resp.Diagnostics.HasError() || configured.IsNull() {
		return false
	}
	if len(names) != 0 && (configured.IsUnknown() || len(want) != len(configured.Elements())) {
		resp.Diagnostics.AddAttributeError(path.Root(nameNodePool), "Pool sizes for instance release must be known at plan time",
			"Supply the pool sizes before planning the decrease.")
		return false
	}

	g := r.group(target, deleteIdentity{id: state.ID.ValueString(), uid: state.UID.ValueString()})
	group := g.groupForPoolPlan(ctx, len(names) != 0, &resp.Diagnostics)
	switch {
	case groupIs(group, k0rdent.InstanceGroupStateUpdating):
		return planAfterOperation(ctx, req, resp, group, want, names)
	case groupIs(group, k0rdent.InstanceGroupStateActive):
		have := instanceGroupPoolsFrom(ctx, state.NodePool, &resp.Diagnostics)
		return g.planNamedRelease(ctx, req, resp, group, want, have, names)
	}
	return false
}

// groupForPoolPlan reads the group and returns nil if the response is
// unusable. Only plans that name hosts fail in that case because the provider
// must verify group membership before release.
func (g heldGroup) groupForPoolPlan(ctx context.Context, namesHosts bool, diags *diag.Diagnostics) *instancegroup.Group {
	group, err := g.r.readGroupForScale(ctx, g.target, g.held.id)
	if !namesHosts {
		return group
	}
	if err == nil && group == nil {
		diags.AddError(fmt.Sprintf("The instance group %q is gone", g.held.id),
			"State holds it, but the platform answers 404 for it, so there are no instances to release. Nothing was sent. "+
				"Run `terraform plan` again without `-refresh=false`. Its refresh drops the row from state and plans a new instance group.")
		return nil
	}
	if err == nil && (g.held.uid == "" || !g.held.identifies(group.Id, uidOf(group.Uid))) {
		err = errors.New("the platform doesn't report this instance group under its ID and UID")
	}
	if err != nil {
		addWaitError(diags, "Could not read the instance group to plan a named release", err)
		return nil
	}
	return group
}

// planAfterOperation defers the decision until apply can wait for the current
// operation to finish. If that operation won't shrink the pool and the
// configuration names no hosts to release, shrinking still
// requires replacement.
func planAfterOperation(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse,
	group *instancegroup.Group, want map[string]int64, names map[string]string) bool {
	resizing, surplus := false, map[string]bool{}
	for id, size := range want {
		pool, _ := groupPool(group, id)
		held, known := pool.HeldCount()
		if len(names) == 0 && pool.DesiredCount > size {
			return false
		}
		surplus[id] = !known || held > size
		resizing = resizing || (known && held != size) || pool.DesiredCount != size
	}
	if !resizing {
		return false
	}
	var release []string
	for _, id := range sortedKeys(names) {
		if surplus[names[id]] {
			release = append(release, id)
		}
	}
	planUnknownState(ctx, req, resp)
	detail := "The apply waits for it to finish, then compares the hosts each pool holds with `node_pool`."
	if len(release) != 0 {
		detail += " If they're still held then, it releases instances " + quoteEach(release) + "."
	}
	resp.Diagnostics.AddWarning("Another operation is running on the instance group", detail)
	return true
}

// planUnknownState turns a plan with no changes into an update.
func planUnknownState(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if sameButOptIn(resp.Plan.Raw, req.State.Raw) {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(nameState), types.StringUnknown())...)
	}
}

func (g heldGroup) planNamedRelease(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse,
	group *instancegroup.Group, want, have map[string]int64, names map[string]string) bool {
	present, err := g.presentHosts(ctx, group, names)
	if err != nil {
		addWaitError(&resp.Diagnostics, nameReleasePlan, err)
		return false
	}
	match := matchNamedHosts(group, present, want, have, &resp.Diagnostics)
	if match.replaces {
		resp.RequiresReplace.Append(path.Root(nameNodePool))
		return true
	}
	release, stays := match.release, match.stays
	if limit := k0rdent.InstanceGroupScaleRequestInstancesToDeleteMaxItems; len(release) > limit {
		resp.Diagnostics.AddAttributeError(path.Root(nameGroupReleaseInstances), nameReleasePlan,
			fmt.Sprintf("Choose at most %d instances for one shrink.", limit))
		return false
	}
	if !stays {
		warnKeptHosts(present.without(release), &resp.Diagnostics)
	}
	// The refresh can see an operation that ended short before this read.
	busy := priorState(ctx, req.State) == string(k0rdent.InstanceGroupStateUpdating)
	if stays || (match.short && busy) {
		planUnknownState(ctx, req, resp)
	}
	if len(release) != 0 {
		// Terraform plans again during apply and rejects previously known
		// values that become unknown. A plan without a release can't
		// add one at that point.
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(nameState), types.StringUnknown())...)
		resp.Diagnostics.AddWarning("Instance group will release named hosts", "Instance IDs to release "+quoteEach(sortedKeys(release))+".")
		late, err := g.lateCompetitor(ctx, group, loadUnansweredReleases(ctx, req.Private), release)
		if err != nil {
			addWaitError(&resp.Diagnostics, nameReleasePlan, err)
			return false
		}
		if late != nil {
			resp.Diagnostics.AddAttributeWarning(path.Root(nameGroupReleaseInstances), "The apply waits for an earlier release",
				"The platform "+late.outcome()+". The apply waits until then or until those instances are gone. It releases the ones named now only if their pools still hold more hosts than `node_pool` asks for.")
		}
	}
	// A decrease that the live group already made needs no replacement.
	_, shrinks := retainedPoolChanges(want, have)
	return len(release) != 0 || stays || shrinks
}

// namedHostMatch records the result of comparing each pool's excess host count
// with the hosts selected for release.
type namedHostMatch struct {
	release  releasedHosts
	replaces bool // too few hosts are named for the required decrease
	stays    bool // the named hosts don't match the surplus
	short    bool // a pool holds fewer hosts than its size
}

// matchNamedHosts compares each pool's surplus with the hosts named in it. It
// stops at the first pool that needs a replacement.
func matchNamedHosts(group *instancegroup.Group, present releasedHosts, want, have map[string]int64, diags *diag.Diagnostics) namedHostMatch {
	var match namedHostMatch
	for _, id := range sortedKeys(want) {
		pool, ok := groupPool(group, id)
		if !ok {
			continue
		}
		held, hosts := heldOrDesired(pool), present.inPool(id)
		named, extra := int64(len(hosts)), held-want[id]
		before, managed := have[id]
		match.short = match.short || extra < 0
		switch {
		case extra <= 0 || !shrinksPool(before, managed, want[id], pool.DesiredCount):
		case named == extra:
			match.release = match.release.with(hosts)
		case named < extra && pool.DesiredCount > want[id]:
			// Released IDs can't cover a decrease that names no host.
			match.replaces = true
			return match
		case named == 0:
			// The platform already accepted a release to this size. The refresh warned.
		default:
			// Warn here because an error would also block destroy.
			match.stays = true
			diags.AddAttributeWarning(path.Root(nameNodePool).AtMapKey(id), "The named instances don't match the pool's size",
				fmt.Sprintf("Pool %q holds %d hosts and is configured for %d, and `release_instances` names %d of them. The apply can't release them and fails. %s",
					id, held, want[id], named, surplusAdvice(held)))
		}
	}
	return match
}

func warnKeptHosts(kept releasedHosts, diags *diag.Diagnostics) {
	if len(kept) == 0 {
		return
	}
	diags.AddAttributeWarning(path.Root(nameGroupReleaseInstances), "Named instances stay in the instance group",
		"Their pools aren't configured for fewer hosts than they hold, so this plan doesn't release instances "+
			quoteEach(sortedKeys(kept))+". To release them, lower the size of each pool in `node_pool`. To keep them, remove their IDs.")
}

// releaseHosts sends the named hosts and waits until they have left the group.
// scale records whether a send got no answer.
func (g heldGroup) releaseHosts(ctx context.Context, release releasedHosts, want map[string]int64, scale *groupScaleAttempt) error {
	ids := sortedKeys(release)
	scale.fits = func(ctx context.Context, group *instancegroup.Group) error {
		if err := release.fits(group, want); err != nil {
			return err
		}
		present, err := g.presentHosts(ctx, group, release.pools())
		if err != nil {
			return err
		}
		if err = present.checkIdle(); err != nil {
			return err
		}
		// A release can land while listing hosts. Check the pool counts again
		// so this request can't take the pool below its planned size.
		group, err = g.scaleTarget(ctx)
		if err != nil {
			return err
		}
		return release.fits(group, want)
	}
	if err := g.sendScale(ctx, k0rdent.InstanceGroupScaleRequest{InstancesToDelete: &ids}, scale); err != nil && !errors.Is(err, errReleaseReached) {
		return err
	}
	return waitFor(ctx, g.r.meta.Wait, "the named instances to leave the group", func(ctx context.Context) (bool, error) {
		group, err := g.settledGroup(ctx, nil)
		if err != nil {
			return false, err
		}
		present, err := g.presentHosts(ctx, group, release.pools())
		if err != nil || len(present) == 0 {
			return err == nil, err
		}
		held := fmt.Errorf("the group still holds instances %s", quoteEach(sortedKeys(present)))
		if reason := reasonString(group.StateReason); reason != "" {
			return false, fmt.Errorf("the platform's release failed with `%s`: %s. %w", reason, deref(group.StateMessage), held)
		}
		// The host list can lag the group.
		return false, provisionalFailure{err: held}
	})
}

func releaseAdvice(err error) string {
	if refused, ok := errors.AsType[*k0rdent.APIError](err); ok && refused.HasReason("INSTANCES_NOT_DEPROVISIONED") {
		return "Deprovision the hosts named above, then apply again."
	}
	return "Apply again. It reads which hosts the group holds and sends only what's left to release."
}

const unknownPlannedGroupRelease = "Instance release must be known at plan time"

func plannedGroupRelease(ctx context.Context, config attributeGetter, diags *diag.Diagnostics) map[string]string {
	at := path.Root(nameGroupReleaseInstances)
	var value types.Map
	diags.Append(config.GetAttribute(ctx, at, &value)...)
	if value.IsUnknown() {
		diags.AddAttributeError(at, unknownPlannedGroupRelease, "Supply the pool keys and instance IDs before planning the decrease.")
		return nil
	}
	return groupReleaseIDs(ctx, at, value, diags)
}

// groupReleaseIDs returns the pool of each instance ID in `release_instances`.
func groupReleaseIDs(ctx context.Context, at path.Path, value types.Map, diags *diag.Diagnostics) map[string]string {
	ids := map[string]string{}
	var pools map[string]types.Set
	diags.Append(value.ElementsAs(ctx, &pools, false)...)
	for _, pool := range sortedKeys(pools) {
		readGroupReleaseIDs(ctx, pools[pool], at.AtMapKey(pool), pool, ids, diags)
	}
	return ids
}

func readGroupReleaseIDs(ctx context.Context, set types.Set, at path.Path, pool string, ids map[string]string, diags *diag.Diagnostics) {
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
