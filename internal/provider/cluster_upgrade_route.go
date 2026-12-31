package provider

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster/template"
)

type upgradeVersions struct{ cluster.VersionIndex }

func indexUpgradeVersions(versions []k0rdent.ClusterTypeVersion) upgradeVersions {
	return upgradeVersions{cluster.VersionHistory(versions).ByID()}
}

func (byID upgradeVersions) path(boundID, targetID string) ([]k0rdent.ClusterTypeVersion, string) {
	bound, ok := byID.Get(boundID)
	if !ok {
		return nil, fmt.Sprintf("State has the cluster bound to version id %q, which its "+
			"ClusterType does not list, so there is no telling whether %q is later.", boundID, targetID)
	}
	target, ok := byID.Get(targetID)
	if !ok {
		return nil, fmt.Sprintf("`cluster_type` names version id %q, which is not a version of this "+
			"cluster's ClusterType. A cluster moves only between versions of the ClusterType it was "+
			"created from; naming another ClusterType replaces the cluster.", targetID)
	}
	from, to := *bound.Version, *target.Version
	switch {
	case to == from:
		return nil, ""
	case to < from:
		return nil, fmt.Sprintf("`cluster_type` names version %d, and state has the cluster on version %d. "+
			"Upgrades are forward-only, so the cluster cannot be moved back, and replacing it would "+
			"destroy it to change a version. If the cluster was upgraded outside Terraform, set "+
			"`cluster_type` to the version a refresh records. To rebuild it at an earlier version on purpose, "+
			"destroy it first, then apply.", to, from)
	case target.Status != k0rdent.ClusterTypeVersionStatusAvailable:
		return nil, fmt.Sprintf("Version %d is `%s`. Only an `available` version can be upgraded to.",
			to, target.Status)
	}

	return byID.AvailableSteps(from, to), ""
}

func (r *clusterResource) versionBetween(ctx context.Context, region, from, at, to string) bool {
	if !sameClusterType(from, at) || !sameClusterType(at, to) {
		return false
	}
	typeID, fromID := refTypeAndVersion(from)
	_, atID := refTypeAndVersion(at)
	_, toID := refTypeAndVersion(to)
	// Reject a version as stale if it doesn't appear on the upgrade path.
	var unread diag.Diagnostics
	versions, ok := listVersions(ctx, r.meta, region, typeID, nil, &unread)
	if !ok {
		return false
	}
	index := indexUpgradeVersions(versions)
	first, haveFirst := index.Get(fromID)
	now, haveNow := index.Get(atID)
	last, haveLast := index.Get(toID)
	return haveFirst && haveNow && haveLast && *first.Version < *now.Version && *now.Version < *last.Version
}

func (v versionBounds) fits(pool string, count int) bool {
	return poolCountFits(v.pools[pool], int64(count))
}

func (v versionBounds) allows(pool string) string {
	return fmt.Sprintf("version %d allows %s", v.number, poolCountRange(v.pools[pool]))
}

type upgradeRoute struct {
	steps  []k0rdent.ClusterTypeVersion
	bounds []versionBounds
	// catalogs is the bound version's snapshot, then each step's.
	catalogs            []template.ClusterType
	kubernetes          string
	syntheticPoolGrowth bool
}

// Set by the acceptance harness only for the binary that exercises synthetic pool additions.
var linkedSyntheticUpgradePoolGrowth string

// firstListing finds the first catalog that lists id, including the bound
// version's catalog at index 0.
func (rt upgradeRoute) firstListing(id string) (pool template.ClusterTypeNodePool, at int, found bool) {
	for i, catalog := range rt.catalogs {
		for _, listed := range catalog.NodePools {
			if listed.Id == id {
				return listed, i, true
			}
		}
	}
	return pool, 0, false
}

func (r *clusterResource) route(ctx context.Context, region, bound, want string, diags *diag.Diagnostics) (upgradeRoute, string, bool) {
	typeID, boundID := refTypeAndVersion(bound)
	_, wantID := refTypeAndVersion(want)
	versions, ok := listVersions(ctx, r.meta, region, typeID, nil, diags)
	if !ok {
		return upgradeRoute{}, "", false
	}
	index := indexUpgradeVersions(versions)
	steps, refusal := index.path(boundID, wantID)
	if len(steps) == 0 {
		return upgradeRoute{}, refusal, true
	}
	from, _ := index.Get(boundID)
	held, found := readHistoryVersion(ctx, r.meta, region, typeID, from, diags)
	if !found {
		return upgradeRoute{}, "", false
	}
	out := upgradeRoute{steps: steps, bounds: []versionBounds{newVersionBounds(*from.Version, held.NodePools)}, catalogs: []template.ClusterType{held}}
	out.syntheticPoolGrowth = r.meta.syntheticUpgradePoolGrowth || linkedSyntheticUpgradePoolGrowth == "true"
	for _, step := range steps {
		v, found := readHistoryVersion(ctx, r.meta, region, typeID, step, diags)
		if !found {
			return upgradeRoute{}, "", false
		}
		number := *step.Version
		if v.K8s == nil {
			return upgradeRoute{}, fmt.Sprintf("Version %d is the next available version on the way and has "+
				"no Kubernetes configuration, so the platform cannot upgrade a Kubernetes cluster into it. "+
				"It does not skip such a version either, so no later version is reachable by upgrade until "+
				"version %d is deprecated on the platform.", number, number), true
		}
		out.kubernetes = v.K8s.K0sVersion
		out.bounds = append(out.bounds, newVersionBounds(number, v.NodePools))
		out.catalogs = append(out.catalogs, v)
	}
	return out, "", true
}

// at[pool] = k sends that pool's scale while the cluster is on bounds[k], before step k+1.
func schedulePools(have, want map[string]int, rt upgradeRoute) (map[string]int, string) {
	if refusal := rt.refuseMissingPool(have, want); refusal != "" {
		return nil, refusal
	}
	return rt.scheduleExistingPools(have, want)
}

func (rt upgradeRoute) scheduleExistingPools(have, want map[string]int) (map[string]int, string) {
	route := rt.bounds
	at := map[string]int{}
	for _, pool := range sortedKeys(have) {
		c := have[pool]
		n, managed := want[pool]
		if !managed {
			n = c
		}
		k, ok := earliestStep(pool, c, n, route)
		if !ok {
			var all []string
			for _, v := range route {
				all = append(all, v.allows(pool))
			}
			if c == n {
				return nil, fmt.Sprintf("Node pool %q has %d nodes, which the route does not allow throughout: "+
					"%s. The platform refuses an upgrade into a version whose bounds the current count "+
					"breaks. Set `node_pool[%q].node_count` to a count every version on the way allows.",
					pool, c, strings.Join(all, ", "), pool)
			}
			return nil, fmt.Sprintf("Node pool %q cannot go from %d to %d across this upgrade: %s. A scale "+
				"is checked against the version the cluster is on and an upgrade against the version it "+
				"moves to, and no order of the two keeps the pool within bounds throughout. Choose a count "+
				"every version on the way allows, or upgrade in smaller steps.",
				pool, c, n, strings.Join(all, ", "))
		}
		if c != n {
			at[pool] = k
		}
	}
	rt.deferShrinks(have, want, at)
	return at, ""
}

const missingUpgradePool = "An upgrade cannot add node pool "

func missingUpgradePoolWarning(refusal string) string {
	if !strings.Contains(refusal, missingUpgradePool) {
		return ""
	}
	return strings.Replace(refusal, missingUpgradePool, "An in-place upgrade can't add node pool ", 1) +
		" A replacement can create the pool if the target ClusterType version lists it." +
		" If apply would upgrade the existing cluster and the pool is still missing, apply stops before changing the cluster." +
		" Terraform can delete dependents before it asks for the upgrade." +
		" If the plan shows an in-place update and deletes a dependent, undo the pool edit and plan again." +
		" `terraform destroy` isn't affected."
}

func (rt upgradeRoute) refuseMissingPool(have, want map[string]int) string {
	for _, pool := range sortedKeys(want) {
		if _, present := have[pool]; present {
			continue
		}
		if rt.syntheticPoolGrowth {
			if _, at, listed := rt.firstListing(pool); listed && at > 0 {
				continue
			}
		}
		if len(rt.bounds) != 0 {
			if _, listed := rt.bounds[0].pools[pool]; listed {
				return fmt.Sprintf("The platform reports no pool %q on this cluster, though the cluster's ClusterType version lists it. ", pool) + missingPoolRefusal(pool)
			}
		}
		return missingPoolRefusal(pool)
	}
	return ""
}

func missingPoolRefusal(pool string) string {
	return fmt.Sprintf(missingUpgradePool+"%q. Remove `node_pool[%q]` from the configuration to update this cluster. "+
		"To keep the pool and its settings, create a separate cluster using a ClusterType version that lists it.", pool, pool)
}

// Keep the old nodes until the last growth can run, as long as the next
// version still admits their count.
func (rt upgradeRoute) deferShrinks(have, want, at map[string]int) {
	lastGrowth := rt.lastGrowthStep(have, want, at)
	for pool, step := range at {
		if want[pool] >= have[pool] {
			continue
		}
		for step < lastGrowth && rt.bounds[step+1].fits(pool, have[pool]) {
			step++
		}
		at[pool] = step
	}
}

func (rt upgradeRoute) lastGrowthStep(have, want, at map[string]int) int {
	last := 0
	for pool, desired := range want {
		if current, present := have[pool]; present {
			if desired > current {
				last = max(last, at[pool])
			}
			continue
		}
		listed, addedAt, found := rt.firstListing(pool)
		if !found || addedAt == 0 {
			continue
		}
		if listed.NodeCountDefault != nil && desired <= int(*listed.NodeCountDefault) {
			if *listed.NodeCountDefault > 0 {
				last = max(last, addedAt)
			}
			continue
		}
		// Recheck after the new pool reports its actual count.
		last = len(rt.bounds) - 1
	}
	return last
}

func earliestStep(pool string, current, desired int, route []versionBounds) (int, bool) {
	if len(route) == 0 {
		return 0, false
	}
	if current == desired {
		return 0, poolFitsRoute(pool, current, route[1:])
	}
	step := len(route)
	for step > 0 && route[step-1].fits(pool, desired) {
		step--
	}
	if step == len(route) || !poolFitsRoute(pool, current, route[1:step+1]) {
		return 0, false
	}
	return step, true
}

func poolFitsRoute(pool string, count int, route []versionBounds) bool {
	return !slices.ContainsFunc(route, func(bounds versionBounds) bool {
		return !bounds.fits(pool, count)
	})
}

const (
	versionRefusal   = "Cannot move the cluster to a different version of its ClusterType"
	opUpgradeCluster = "upgrade the cluster"
)
