package provider

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

// loadPoolMetadata records the writes this update planned: the labels and
// taints the configuration sets, and an empty set for each pool whose written
// taints the configuration removed. When the prior state records the pools'
// sets, a set it already holds isn't a planned write, and the recorded sets
// are the base a write may replace.
func (u *clusterUpdate) loadPoolMetadata(ctx context.Context) bool {
	metadata, diags := configuredPoolWrites(ctx, u.req.Config, u.req.State)
	u.resp.Diagnostics.Append(diags...)
	if diags.HasError() {
		return false
	}
	u.poolMetadata = metadata
	if !u.priorRecordsPoolMetadata(ctx) {
		return true
	}
	u.poolMetadataBase = recordedPoolSets(ctx, u.prior.NodePool)
	for id, want := range metadata {
		if have, ok := u.poolMetadataBase[id]; ok {
			want = want.without(have)
		}
		if want.labels == nil && want.taints == nil {
			delete(metadata, id)
		} else {
			metadata[id] = want
		}
	}
	return true
}

// priorRecordsPoolMetadata reports a prior state whose pool sets are reads
// of this cluster. A v0.1.0 row, a deferred read and an unconfirmed create
// have none to plan against.
func (u *clusterUpdate) priorRecordsPoolMetadata(ctx context.Context) bool {
	if u.req == nil || u.prior.UID.ValueString() == "" || !u.hasSavedPlanBase() || !hasKnownValue(u.prior.NodePool) {
		return false
	}
	deferred, _ := deferredPoolMetadataKey.get(ctx, u.req.Private)
	return !deferred
}

func recordedPoolSets(ctx context.Context, pools types.Map) map[string]poolMetadata {
	out := map[string]poolMetadata{}
	for id, value := range pools.Elements() {
		if have, ok := recordedPoolMetadata(ctx, value); ok {
			out[id] = have
		}
	}
	return out
}

// poolMetadataRecorded reports that state already records every pool set
// the configuration writes. Only then can an update that keeps the pool
// counts skip the cluster: a set it doesn't record still has to be sent.
func poolMetadataRecorded(ctx context.Context, config tfsdk.Config, state tfsdk.State) bool {
	writes, diags := configuredPoolWrites(ctx, config, state)
	if diags.HasError() {
		return false
	}
	if len(writes) == 0 {
		return true
	}
	var prior types.Map
	if state.GetAttribute(ctx, path.Root(nameNodePool), &prior).HasError() {
		return false
	}
	for id, want := range writes {
		have, ok := recordedPoolMetadata(ctx, prior.Elements()[id])
		if want = want.without(have); !ok || want.labels != nil || want.taints != nil {
			return false
		}
	}
	return true
}

// admitPoolMetadata refuses, before anything is sent, labels or taints for a
// pool this update's upgrade adds, and sets another client changed since the
// plan. Sets the upgrade gives the pool it adds aren't written. It checks the
// preflight's read of the cluster, so an update that made none has nothing to
// admit. A read that answered without its `nodePools` field reports no pool.
// Each pool checked here is then refused as unreported, as it is when the
// read leaves out that pool alone.
func (u *clusterUpdate) admitPoolMetadata(ctx context.Context) bool {
	if !u.confirmation.found {
		return true
	}
	change, _ := classifyRefChange(u.plan.ClusterType.ValueString(), boundRef(u.state), k0rdent.ClusterState(u.state.State.ValueString()))
	upgrade := change == refUpgrade || change == refRefused
	recovering := cancellable(cluster.LifecycleState(u.live)) && u.resumesCreate()
	if upgrade && !recovering && !u.admitKeptPoolSets(ctx) {
		return false
	}
	if len(u.poolMetadata) == 0 {
		return true
	}
	if upgrade && !u.admitIntroducedPools(ctx) {
		return false
	}
	// The create recovery waits and repeats admission on its settled read.
	if recovering {
		return u.checkScheduledPoolPresence()
	}
	_, ok := u.poolMetadataEntriesOnceSettled(ctx)
	return ok
}

// admitKeptPoolSets refuses an upgrade whose plan shows a pool keeping the
// `labels` or `effective_taints` state records, as keepUpgradedPoolMetadata
// plans them, when the platform reports others: another client changed them
// after the plan, and the apply would record the plan's sets over the
// platform's. A field the configuration sets plans the configuration's value,
// not a read, and a field this update writes, such as the empty taints that
// clear the ones the configuration removed, plans the write's outcome. Both
// are left to the write's own checks. A read that leaves out a pool state
// records can't show its kept sets, so it's refused too: a pool the upgrade
// adds has none in state to check. Nor can a read made while the cluster is
// `updating`: a change another client sent would land during the upgrade's
// own wait, so that operation is waited out before the sets are compared.
// The time that takes counts against `timeouts.update`.
func (u *clusterUpdate) admitKeptPoolSets(ctx context.Context) bool {
	if !u.hasKeptPoolPlan(ctx) {
		return true
	}
	if cancellable(cluster.LifecycleState(u.live)) {
		if !u.awaitRunningOperation(ctx, "The cluster did not settle before the upgrade", "Nothing was sent.") {
			return false
		}
	}
	changed, unreported := u.keptPoolDifferences(ctx, u.live)
	if len(unreported) != 0 {
		addUnreportedPoolsError(&u.resp.Diagnostics, unreported,
			"before the upgrade, so the labels and taints the plan shows them keeping couldn't be checked. Nothing was sent.")
		return false
	}
	if len(changed) != 0 {
		u.resp.Diagnostics.AddError("The node pools' labels or taints changed after the plan",
			fmt.Sprintf("The platform's sets for %s changed since the plan, which shows the upgrade keeping them as they were. "+
				"Applying it would record the plan's sets over the platform's, so nothing was sent. Plan again to see the "+
				"sets the platform reports now, then apply the new plan.", strings.Join(changed, ", ")))
		return false
	}
	return true
}

func (u *clusterUpdate) hasKeptPoolPlan(ctx context.Context) bool {
	return u.priorRecordsPoolMetadata(ctx) && hasKnownValue(u.plan.NodePool)
}

func (u *clusterUpdate) keptPoolDifferences(ctx context.Context, live cluster.Observation) (changed, unreported []string) {
	pools, recorded, kept := livePools(live), recordedPoolSets(ctx, u.prior.NodePool), u.keptPoolSets(ctx)
	for _, id := range sortedKeys(kept) {
		pool, found := pools[id]
		_, inState := recorded[id]
		switch {
		case found:
			changed = append(changed, changedKeptSets(id, kept[id], pool)...)
		case inState:
			unreported = append(unreported, id)
		}
	}
	return changed, unreported
}

// checkKeptPoolSets checks the last verified, settled read before an upgrade,
// including resends and later steps. Another operation may have settled
// since the read that admitted the upgrade.
func (u *clusterUpdate) checkKeptPoolSets(ctx context.Context, live cluster.Observation) error {
	if !u.hasKeptPoolPlan(ctx) {
		return nil
	}
	changed, unreported := u.keptPoolDifferences(ctx, live)
	if len(unreported) != 0 {
		return fmt.Errorf("the cluster no longer reports node pools %s, so the sets the upgrade keeps can't be checked. Plan again before upgrading", strings.Join(unreported, ", "))
	}
	if len(changed) != 0 {
		return staleClusterField(strings.Join(changed, ", "))
	}
	return nil
}

// keptPoolSets is, for each pool the plan shows, the known `labels` and
// `effective_taints` it shows the upgrade keeping: those the configuration
// doesn't set and this update doesn't write. A pool with neither is left out.
func (u *clusterUpdate) keptPoolSets(ctx context.Context) map[string]poolMetadata {
	written, out := configuredFields(ctx, u.req.Config), map[string]poolMetadata{}
	for id, value := range u.plan.NodePool.Elements() {
		shown, kept := plannedPoolSets(ctx, value), poolMetadata{}
		if !written[id].labels && u.poolMetadata[id].labels == nil {
			kept.labels = shown.labels
		}
		if !written[id].taints && u.poolMetadata[id].taints == nil {
			kept.taints = shown.taints
		}
		if kept.labels != nil || kept.taints != nil {
			out[id] = kept
		}
	}
	return out
}

func changedKeptSets(id string, kept poolMetadata, pool cluster.Pool) []string {
	var changed []string
	if kept.labels != nil && !sameLabels(kept.labels, pool.Labels) {
		changed = append(changed, fmt.Sprintf("`node_pool[%q].%s`", id, nameLabels))
	}
	if kept.taints != nil && !sameTaints(kept.taints, pool.Taints) {
		changed = append(changed, fmt.Sprintf("`node_pool[%q].%s`", id, nameEffectiveTaints))
	}
	return changed
}

// plannedPoolSets is a pool's `labels` and `effective_taints` as the plan
// shows them, with null as none. A field the plan leaves unknown is nil.
func plannedPoolSets(ctx context.Context, planned attr.Value) poolMetadata {
	pool, ok := planned.(types.Object)
	if !ok || !hasKnownValue(pool) {
		return poolMetadata{}
	}
	attrs, shown := pool.Attributes(), map[string]attr.Value{}
	if labels, isMap := attrs[nameLabels].(types.Map); isMap && knownThrough(ctx, labels) {
		shown[nameLabels] = nullToEmptyMap(labels)
	}
	if taints, isList := attrs[nameEffectiveTaints].(types.List); isList && knownThrough(ctx, taints) {
		shown[nameTaints] = nullToEmptyList(taints)
	}
	out, diags := poolMetadataOf(ctx, shown)
	if diags.HasError() {
		return poolMetadata{}
	}
	return out
}

// admitIntroducedPools handles the sets for each pool the preflight's read
// doesn't report during an upgrade. A pool the bound version lists is one the
// cluster has, which poolMetadataEntries refuses. For a pool only the upgrade
// adds, sets the first version on the way to list it already gives the pool
// need no write and are dropped, kept in introducedPoolSets for the upgrade
// to check against the route it takes. Others are refused, as are all of
// them when the route can't be read.
func (u *clusterUpdate) admitIntroducedPools(ctx context.Context) bool {
	live := livePools(u.live)
	for _, id := range sortedKeys(u.poolMetadata) {
		if _, present := live[id]; present {
			continue
		}
		pool, introduced, ok := u.r.introducedPool(ctx, u.h.target.region, boundRef(u.state), u.plan.ClusterType.ValueString(), id, &u.resp.Diagnostics)
		switch {
		case u.resp.Diagnostics.HasError():
			return false
		case ok && !introduced:
			// The read left out a pool the cluster has. It keeps its write.
		case ok && u.poolMetadata[id].matches(pool):
			if u.introducedPoolSets == nil {
				u.introducedPoolSets = map[string]poolMetadata{}
			}
			u.introducedPoolSets[id] = u.poolMetadata[id]
			delete(u.poolMetadata, id)
		default:
			addIntroducedPoolMetadataError(&u.resp.Diagnostics, id)
		}
	}
	return !u.resp.Diagnostics.HasError()
}

// routeGivesIntroducedSets checks the sets admission dropped for pools the
// upgrade adds against the route the next step takes: each pool must first
// appear at a version that gives it those sets. A route that changed since
// admission, such as one that now skips a version deprecated in between,
// can add a pool at another version with other defaults, so the step is
// refused before anything is sent for it, as admission refuses such sets. A
// pool the bound version lists has already appeared with its sets.
func routeGivesIntroducedSets(rt upgradeRoute, introduced map[string]poolMetadata, diags *diag.Diagnostics) bool {
	for _, id := range sortedKeys(introduced) {
		pool, at, found := rt.firstListing(id)
		if found && at == 0 {
			continue
		}
		if !found || !introduced[id].matches(pool) {
			addIntroducedPoolMetadataError(diags, id)
		}
	}
	return !diags.HasError()
}

// poolMetadataEntries is the nodePools update that brings live to the
// planned sets. It refuses a set that is neither the planned one nor the one
// the plan saw: sending would replace a change the plan never showed. It
// refuses a pool live doesn't report, as it can't tell what to send.
func (u *clusterUpdate) poolMetadataEntries(live cluster.Observation) ([]k0rdent.ClusterNodePoolUpdate, bool) {
	entries, missing := poolMetadataUpdates(u.poolMetadata, live)
	if len(missing) != 0 {
		addUnreportedPoolsError(&u.resp.Diagnostics, missing, "before the change. The labels and taints weren't sent.")
		return nil, false
	}
	pools := livePools(live)
	var changed []string
	for _, e := range entries {
		for _, field := range changedSince(u.poolMetadataBase[e.Id], e, pools[e.Id]) {
			changed = append(changed, fmt.Sprintf("`node_pool[%q].%s`", e.Id, field))
		}
	}
	if len(changed) != 0 {
		u.resp.Diagnostics.AddError("The node pools' labels or taints changed after the plan",
			fmt.Sprintf("The platform's sets for %s are no longer the ones this plan was made from, and applying it would replace them. "+
				"The labels and taints weren't sent. Plan again to see the sets the platform reports now, then apply the new plan.",
				strings.Join(changed, ", ")))
		return nil, false
	}
	return entries, true
}

// awaitRunningOperation waits out the operation the cluster is running and
// records the observation that settled the wait. A read made while a `nodePools` change runs shows
// each pool's sets from before it, with the change still to land. summary
// heads the error when the wait fails, and unsent names what wasn't sent.
func (u *clusterUpdate) awaitRunningOperation(ctx context.Context, summary, unsent string) bool {
	wait := clusterSettlement{"the cluster to finish the operation it is running",
		u.updateReader("node pool labels and taints preflight"), clusterReadStates}
	settled, err := u.r.settleCluster(ctx, u.h, wait, clusterWaitStart{budget: ctx})
	if err != nil {
		addClusterWaitError(&u.resp.Diagnostics, summary,
			unsent+" Apply again once the cluster reads `active`, or raise `timeouts.update`.", err)
		return false
	}
	answer := u.h.classifyAnswer(clusterAnswer{cluster: settled})
	if !u.acceptConfirmation(ctx, answer, false) {
		return false
	}
	u.recordObserved(ctx)
	return !u.resp.Diagnostics.HasError()
}

// poolMetadataEntriesOnceSettled checks that scheduled pools are reported,
// then waits out a running operation before comparing any of their sets.
// The operation can restore the saved base or change a set that currently
// matches the plan.
func (u *clusterUpdate) poolMetadataEntriesOnceSettled(ctx context.Context) ([]k0rdent.ClusterNodePoolUpdate, bool) {
	if cancellable(cluster.LifecycleState(u.live)) {
		if !u.checkScheduledPoolPresence() ||
			!u.awaitRunningOperation(ctx, "The cluster did not settle before its node pools' labels and taints could change",
				"The labels and taints weren't sent.") {
			return nil, false
		}
	}
	return u.poolMetadataEntries(u.live)
}

func (u *clusterUpdate) checkScheduledPoolPresence() bool {
	live := livePools(u.live)
	var missing []string
	for _, id := range sortedKeys(u.poolMetadata) {
		if _, found := live[id]; !found {
			missing = append(missing, fmt.Sprintf("%q", id))
		}
	}
	if len(missing) != 0 {
		addUnreportedPoolsError(&u.resp.Diagnostics, missing, "before the change. The labels and taints weren't sent.")
	}
	return len(missing) == 0
}

// checkPoolMetadataBase is the write permit's check of a nodePools update
// against its read, the last before the PATCH: each pool is still reported,
// and no set it sends changed since the plan. A change after the earlier
// confirmation read is refused here.
func (u *clusterUpdate) checkPoolMetadataBase(ctx context.Context, live cluster.Observation) error {
	entries, ok := ctx.Value(clusterPoolMetadataPatchKey{}).([]k0rdent.ClusterNodePoolUpdate)
	if !ok {
		return nil
	}
	pools := livePools(live)
	for _, e := range entries {
		pool, found := pools[e.Id]
		if !found {
			return fmt.Errorf("the cluster no longer reports node pool %q, so its labels and taints can't be checked. Plan again before applying this change", e.Id)
		}
		if fields := changedSince(u.poolMetadataBase[e.Id], e, pool); len(fields) != 0 {
			return staleClusterField(fmt.Sprintf("node pool %q %s", e.Id, strings.Join(fields, " and ")))
		}
	}
	return nil
}

func addUnreportedPoolsError(diags *diag.Diagnostics, pools []string, when string) {
	diags.AddError("The platform didn't report the node pools to change",
		fmt.Sprintf("The cluster's read didn't report pools %s %s Plan again to read the pools the platform reports, then apply the new plan. If a pool stays missing, remove it from `node_pool`.",
			strings.Join(pools, ", "), when))
}

// recordAfterFailedPoolMetadata records the cluster as a fresh read finds
// it before the apply reports the failed change, so state holds what the
// platform settled on rather than the sets from before the write. The read
// keeps its own diagnostics, so the failure already reported doesn't stop
// it, and its own minute, in case the failure was the update's timeout.
func (u *clusterUpdate) recordAfterFailedPoolMetadata(ctx context.Context) {
	readCtx, cancel := outliveOperation(ctx, time.Minute)
	defer cancel()
	reported := u.resp.Diagnostics
	u.resp.Diagnostics = nil
	recorded := u.confirm(readCtx)
	read := u.resp.Diagnostics
	u.resp.Diagnostics = reported
	if !recorded {
		details := make([]string, 0, len(read.Errors()))
		for _, d := range read.Errors() {
			details = append(details, d.Summary()+": "+d.Detail())
		}
		u.resp.Diagnostics.AddWarning("Could not record the cluster after the failed change",
			"State keeps the cluster as it was before the change. A refresh reads it again. "+strings.Join(details, " "))
	}
}
