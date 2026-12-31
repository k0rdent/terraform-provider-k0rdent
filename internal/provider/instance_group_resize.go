package provider

import (
	"fmt"
	"maps"
	"slices"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/instancegroup"
)

// A resize keeps no record between applies, except of a release without an
// answer (see unansweredRelease). Each apply waits until the group is settled, then compares the hosts each pool holds with the configuration.
// If the response is lost, the next apply can check the result after the group
// settles. The platform moves the group to `updating` before responding.
//
// Before retrying, the provider checks the live group. A growth request
// specifies an absolute size and the platform rejects it unless it exceeds the
// current host count. A release identifies hosts by IDs that the
// platform doesn't reuse.

const releaseRefusal = "Could not shrink the instance group"

// groupResize is what one apply sends to move a settled group to its configured sizes.
type groupResize struct {
	want    map[string]int64
	correct instancegroup.PoolTargets // pools whose desired size differs from the hosts they hold
	grow    instancegroup.PoolTargets
	release releasedHosts
	waited  bool // the group can have changed since the metadata update
}

// resizes reports whether this update has pool sizes to settle. Leftover names
// in `release_instances` don't count once their pool has its size.
func (u groupUpdate) resizes(want, prior map[string]int64, names map[string]string) bool {
	for id, size := range want {
		if before, managed := prior[id]; !managed || before != size {
			return true
		}
	}
	observed := u.observed.observedGroup
	if len(want) == 0 || observed == nil {
		return false
	}
	if u.sawOperation() {
		return true
	}
	for _, pool := range names {
		if live, ok := groupPool(observed, pool); ok {
			if held, known := live.HeldCount(); known && held > want[pool] {
				return true
			}
		}
	}
	return false
}

// sawOperation reports that an operation ran when this update was planned or
// started. The pool sizes in state are then what it was asked for.
func (u groupUpdate) sawOperation() bool {
	return u.prior.State.ValueString() == string(k0rdent.InstanceGroupStateUpdating) ||
		groupIs(u.observed.observedGroup, k0rdent.InstanceGroupStateUpdating)
}

// poolChange is one pool's size in the configuration, in state,
// and on the platform.
type poolChange struct {
	id                   string
	size, before         int64
	managed              bool // state holds a size for the pool
	held, desired, named int64
}

// grows reports whether the plan asks for more hosts than the pool holds.
func (c poolChange) grows() bool {
	return c.held < c.size && (!c.managed || c.before < c.size)
}

// releasesNamed reports whether releasing the named hosts brings the pool to its size.
func (c poolChange) releasesNamed() bool {
	return c.held > c.size && c.named == c.held-c.size && shrinksPool(c.before, c.managed, c.size, c.desired)
}

// holdsItsSize reports whether the pool can stay at its current size without
// adding or releasing hosts. A pool can reach its target size by losing other
// hosts while the named hosts remain. That release is still pending.
func (c poolChange) holdsItsSize() bool {
	return c.held == c.size && (c.before <= c.size || !c.managed || c.named == 0)
}

// poolSteps collects what each pool needs before any of it is sent.
type poolSteps struct {
	correct, grow map[string]int64
	release       releasedHosts
}

// correctDesired requests a desired size equal to the current host count. For
// an empty pool with a released reservation, the platform uses the growth
// target directly and rejects a correction to 0.
func (s *poolSteps) correctDesired(c poolChange) {
	if c.held != c.desired && c.held != 0 {
		s.correct[c.id] = c.held
	}
}

// add reports whether the plan can bring the pool to its configured size. With
// sawOperation set, the update may need to finish a resize even if the planned
// size hasn't changed.
func (s *poolSteps) add(c poolChange, hosts releasedHosts, sawOperation bool) bool {
	unchanged := c.managed && c.before == c.size
	switch {
	case c.grows():
		s.grow[c.id] = c.size
		s.correctDesired(c)
	case c.releasesNamed():
		s.release = s.release.with(hosts)
	case c.holdsItsSize():
		s.correctDesired(c)
	case unchanged && !sawOperation && c.held < c.size:
		// The plan didn't change this pool. The next plan shows its drift.
	case unchanged && c.named == 0 && c.held > c.size:
		// The refresh warned about these hosts, and nobody asked to release them.
	default:
		return false
	}
	return true
}

func (u groupUpdate) planResize(group *instancegroup.Group, want, prior map[string]int64, names map[string]string) groupResize {
	const summary = "Could not resize the instance group"
	diags := &u.resp.Diagnostics
	resize := groupResize{want: want}
	present, err := u.group.presentHosts(u.ctx, group, names)
	if err != nil {
		addWaitError(diags, summary, err)
		return resize
	}
	steps := poolSteps{correct: map[string]int64{}, grow: map[string]int64{}}
	for _, id := range sortedKeys(want) {
		size := want[id]
		before, managed := prior[id]
		pool, ok := groupPool(group, id)
		if !ok {
			if managed && before == size {
				continue
			}
			addNoPoolError(diags, u.group.held.id, id, group.DesiredPoolSizes())
			return resize
		}
		held, known := heldHosts(pool)
		if !known {
			continue // unchanged, because the provider waited for the others
		}
		hosts := present.inPool(id)
		named := int64(len(hosts))
		change := poolChange{id: id, size: size, before: before, managed: managed, held: held, desired: pool.DesiredCount, named: named}
		if !steps.add(change, hosts, u.sawOperation()) {
			diags.AddAttributeError(path.Root(nameNodePool).AtMapKey(id), summary, redactDiagnosticText(fmt.Sprintf("Pool %q holds %d hosts and is configured for %d, and `release_instances` names %d of them%s. "+
				"This plan can't settle that, so no pool was changed. %s", id, held, size, named, lastFailure(group), unsettledPoolAdvice(held, size))))
			return resize
		}
	}
	resize.release = steps.release
	if err := resize.release.checkIdle(); err != nil {
		diags.AddAttributeError(path.Root(nameGroupReleaseInstances), releaseRefusal, err.Error())
		return resize
	}
	resize.correct, resize.grow = groupPoolTargets(steps.correct, diags), groupPoolTargets(steps.grow, diags)
	return resize
}

// planResizeAfterLateReleases plans the resize. If an earlier release can still
// compete with it, it waits for the outcome and plans again.
func (u groupUpdate) planResizeAfterLateReleases(group *instancegroup.Group, want, prior map[string]int64, names map[string]string) groupResize {
	diags := &u.resp.Diagnostics
	earlier := loadUnansweredReleases(u.ctx, u.resp.Private)
	for waited := false; ; waited = true {
		left, err := u.keepNamedHosts(group, earlier, want, prior, names)
		if err != nil {
			addWaitError(diags, releaseRefusal, err)
			return groupResize{}
		}
		resize := u.planResize(group, want, prior, left)
		resize.waited = waited
		competes := func(r unansweredRelease) bool { return r.competesWith(resize.release) }
		if waited || diags.HasError() || !slices.ContainsFunc(earlier, competes) {
			return resize
		}
		if group, err = u.group.awaitLateReleases(u.ctx, earlier, resize.release); err != nil {
			addAdvisedError(diags, releaseRefusal, releaseAdvice(err), err)
			return resize
		}
	}
}

// keepNamedHosts drops the names in each pool that an earlier release without
// an answer has brought to its size.
func (u groupUpdate) keepNamedHosts(group *instancegroup.Group, earlier []unansweredRelease, want, prior map[string]int64, names map[string]string) (map[string]string, error) {
	reached := releasedHosts{}
	for host, id := range names {
		pool, _ := groupPool(group, id)
		if held, known := pool.HeldCount(); known && held == want[id] && prior[id] > want[id] {
			reached[host] = groupHost{pool: id}
		}
	}
	if !slices.ContainsFunc(earlier, func(r unansweredRelease) bool { return r.competesWith(reached) }) {
		return names, nil
	}
	kept, err := u.group.presentHosts(u.ctx, group, reached.pools())
	if err != nil {
		return nil, err
	}
	if len(kept) != 0 {
		u.resp.Diagnostics.AddAttributeWarning(path.Root(nameGroupReleaseInstances), "Named instances stay in the instance group",
			"The platform carried out an earlier release that it hadn't answered. The pools have their configured size now, so this apply doesn't release instances "+
				quoteEach(sortedKeys(kept))+".")
	}
	left := maps.Clone(names)
	maps.DeleteFunc(left, func(host, _ string) bool { _, done := reached[host]; return done })
	return left, nil
}

func (u groupUpdate) resizeGroup(resize groupResize) {
	ctx, resp, g := u.ctx, u.resp, u.group
	if len(resize.release) != 0 {
		var scale groupScaleAttempt
		if err := g.releaseHosts(ctx, resize.release, resize.want, &scale); err != nil {
			if scale.unanswered {
				resp.Diagnostics.Append(recordUnansweredRelease(ctx, resp.Private, resize.release)...)
			}
			addAdvisedError(&resp.Diagnostics, releaseRefusal, releaseAdvice(err), err)
			return
		}
	}
	// The platform refuses to grow a pool whose desired size isn't the number
	// of hosts it holds. It takes that number as a correction, which provisions nothing.
	if resize.correct.Len() != 0 {
		resp.Diagnostics.Append(g.scaleOnce(ctx, resize.correct.ScaleUpRequest(), &groupScaleAttempt{})...)
	}
	if resize.grow.Len() == 0 || resp.Diagnostics.HasError() {
		return
	}
	scale := groupScaleAttempt{targets: resize.grow}
	resp.Diagnostics.Append(g.scaleOnce(ctx, resize.grow.ScaleUpRequest(), &scale)...)
	if resp.Diagnostics.HasError() {
		return
	}
	failed, settled := g.settleAfterChange(ctx, scale)
	resp.Diagnostics.Append(settled...)
	if failed != nil {
		recordFailedGroupScale(ctx, *failed, u.plan, resp)
	}
}

// poolsToSettle is the size of each pool this update changes or names hosts in.
func poolsToSettle(want, prior map[string]int64, names map[string]string) map[string]int64 {
	pools := map[string]int64{}
	for id, size := range want {
		if before, managed := prior[id]; !managed || before != size {
			pools[id] = size
		}
	}
	for _, id := range names {
		if size, configured := want[id]; configured {
			pools[id] = size
		}
	}
	return pools
}

func (u groupUpdate) updateGroupSizeAndMetadata() (synchronous, leftFailed bool) {
	diags := &u.resp.Diagnostics
	want, prior, decode := groupPoolCounts(u.ctx, u.plan.NodePool, u.prior.NodePool)
	diags.Append(decode...)
	names := groupReleaseIDs(u.ctx, path.Root(nameGroupReleaseInstances), u.plan.ReleaseInstances, diags)
	if diags.HasError() {
		return false, false
	}
	if !u.resizes(want, prior, names) {
		return u.updateGroupMetadataOnly(diags)
	}

	changed := poolsToSettle(want, prior, names)
	group := u.observed.observedGroup
	if !groupIs(group, k0rdent.InstanceGroupStateActive) || u.group.checkSettled(group, changed) != nil {
		var err error
		if group, err = u.group.settledGroup(u.ctx, changed); err != nil {
			addWaitError(diags, "Could not read the settled instance group before resizing it", err)
			return false, false
		}
	}
	if !u.admitPools(group, want, prior, u.changed || len(names) != 0) {
		return false, false
	}
	return u.resizeAndPatchMetadata(group, want, prior, names)
}

func (u groupUpdate) resizeAndPatchMetadata(group *instancegroup.Group, want, prior map[string]int64, names map[string]string) (synchronous, leftFailed bool) {
	diags := &u.resp.Diagnostics
	var resize groupResize
	// A named release has to be possible before a takeover changes the group.
	checkBeforePatch := u.takeover && u.changed && len(names) != 0
	if checkBeforePatch {
		resize = u.planResizeAfterLateReleases(group, want, prior, names)
		if diags.HasError() {
			return false, false
		}
	}
	synchronous, leftFailed = u.patchGroupMetadata(diags)
	if diags.HasError() {
		return synchronous, leftFailed
	}
	if !checkBeforePatch {
		resize = u.planResizeAfterLateReleases(group, want, prior, names)
	}
	if diags.HasError() {
		return synchronous, leftFailed
	}
	u.resizeGroup(resize)
	return synchronous && !resize.waited && len(resize.release) == 0 && resize.grow.Len() == 0, leftFailed
}

func (u groupUpdate) updateGroupMetadataOnly(diags *diag.Diagnostics) (synchronous, leftFailed bool) {
	synchronous, leftFailed = u.patchGroupMetadata(diags)
	if u.changed && !leftFailed && !synchronous && !diags.HasError() {
		_, settled := u.group.settleAfterChange(u.ctx, groupScaleAttempt{})
		diags.Append(settled...)
	}
	return synchronous, leftFailed
}

// admitPools makes the plan's pool checks again before the first write.
func (u groupUpdate) admitPools(group *instancegroup.Group, want, prior map[string]int64, requireBounds bool) bool {
	var found diag.Diagnostics
	held := group.DesiredPoolSizes()
	for _, id := range addedPoolIDs(want, prior) {
		if _, ok := groupPool(group, id); !ok {
			addNoPoolError(&found, u.group.held.id, id, held)
		}
	}
	if !found.HasError() {
		have := map[string]int64{}
		for id := range want {
			if size, managed := prior[id]; managed {
				have[id] = size
			} else if size, there := held[id]; there {
				have[id] = size
			}
		}
		// A resize on its own can let the platform check the bounds.
		// A metadata or release request can have changed the group first.
		found.Append(refusePoolBounds(u.ctx, u.group.r.meta, u.target.region, u.prior.ClusterTypeResolved.ValueString(), poolResizeCounts{want: want, have: have}, "size", requireBounds)...)
	}
	u.resp.Diagnostics.Append(explained(found, "This apply sent nothing that changes the instance group.")...)
	return !found.HasError()
}
