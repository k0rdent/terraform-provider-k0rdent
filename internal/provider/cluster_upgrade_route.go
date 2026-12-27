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
	// A version that can't be placed on the way is refused as a stale one.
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
	catalogs   []template.ClusterType
	kubernetes string
}

// firstListing is pool id from the first version on the route whose catalog
// lists it, the bound one included: a pool materializes on the step to that
// version, with its sets, and keeps them through the later steps. at is that
// version's place on the route, 0 for the bound one.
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

// at[pool] = k sends that pool's scale while the cluster is on route[k], before step k+1.
func schedulePools(have, want map[string]int, route []versionBounds) (map[string]int, string) {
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
	return at, ""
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
