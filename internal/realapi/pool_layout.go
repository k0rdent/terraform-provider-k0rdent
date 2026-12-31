package realapi

import (
	"cmp"
	"fmt"
	"path"
	"slices"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

type PoolWalkthroughLayout struct {
	Primary, Secondary, Control    string
	Initial, Second, SecondMinimum int
	Grown                          int
	Baseline, Create, Grow         int64
	Skip, GrowSkip                 string
	// FromZero empties the primary pool and grows it back to Grown, because no
	// worker pool of the type can hold two nodes.
	FromZero bool
}

func (l PoolWalkthroughLayout) initialCounts() map[string]int {
	counts := map[string]int{l.Primary: l.Initial}
	if l.Control != "" {
		counts[l.Control] = 1
	}
	if l.Secondary != "" {
		counts[l.Secondary] = l.Second
	}
	return counts
}

func (l PoolWalkthroughLayout) Peak() int64 { return max(l.Baseline, l.Create, l.Grow) }

// OrGrowthFromZero shows the growth from zero to one on a cluster type whose worker
// pools hold one node at most. Any pool with room for two leaves the layout as it is.
func (l PoolWalkthroughLayout) OrGrowthFromZero(pools []k0rdent.ClusterTypeNodePool) PoolWalkthroughLayout {
	if l.Primary == "" || l.Grown != 0 || l.Initial != 1 {
		return l
	}
	for _, p := range pools {
		if p.Role == k0rdent.NodePoolRoleWorker && (poolFits(p, 2) || p.Id == l.Primary && poolMinimum(p) > 0) {
			return l
		}
	}
	l.FromZero, l.Grown, l.Grow, l.GrowSkip = true, 1, l.Create, ""
	return l
}

// grownFrom is the primary pool's size right before the growth.
func (l PoolWalkthroughLayout) grownFrom() int {
	if l.FromZero {
		return 0
	}
	return l.Initial
}

// MachineNeeds gives the most machines of each type the full walkthrough
// needs in any one of its baseline, create and growth steps.
func (l PoolWalkthroughLayout) MachineNeeds(pools []k0rdent.ClusterTypeNodePool) map[string]int64 {
	pools = sortedPools(pools)
	counts, host := baselinePools(pools)
	peak, create, grow := map[string]int64{}, map[string]int64{}, map[string]int64{}
	for _, p := range pools {
		kind := path.Base(p.MachineType)
		n := counts[p.Id]
		peak[kind] += int64(n + hostPoolCount(p, host))
		initial, grown := n, n
		switch p.Id {
		case l.Primary:
			initial, grown = l.Initial, l.Grown
		case l.Secondary:
			initial = l.Second
		}
		create[kind] += int64(initial)
		grow[kind] += int64(grown)
	}
	for kind := range peak {
		peak[kind] = max(peak[kind], create[kind], grow[kind])
	}
	return peak
}

func poolMinimum(p k0rdent.ClusterTypeNodePool) int {
	if p.NodeCountMin == nil {
		return 0
	}
	return int(*p.NodeCountMin)
}

func poolDefault(p k0rdent.ClusterTypeNodePool) int {
	if p.NodeCountDefault == nil {
		return poolMinimum(p)
	}
	return int(*p.NodeCountDefault)
}

func poolFits(p k0rdent.ClusterTypeNodePool, n int) bool {
	return p.NodeCountMax == nil || int(*p.NodeCountMax) >= n
}

// baselinePools mirrors the published walkthrough's initial apply. On types
// without a usable worker, the hardware overlay puts the host in a usable
// catalog pool and leaves the cluster's pools at their defaults.
func baselinePools(pools []k0rdent.ClusterTypeNodePool) (map[string]int, string) {
	counts := make(map[string]int, len(pools))
	var firstWorker, host string
	for _, p := range pools {
		counts[p.Id] = poolDefault(p)
		if p.Role != k0rdent.NodePoolRoleWorker {
			continue
		}
		if firstWorker == "" || poolMinimum(p) > 0 {
			counts[p.Id] = poolMinimum(p)
		}
		if firstWorker == "" {
			firstWorker = p.Id
		}
		if host == "" && poolFits(p, 1) {
			host = p.Id
		}
	}
	if host == "" {
		host = firstPoolForHost(pools)
	}
	return counts, host
}

func firstPoolForHost(pools []k0rdent.ClusterTypeNodePool) string {
	for _, p := range pools {
		if poolFits(p, 1) {
			return p.Id
		}
	}
	return ""
}

func baselinePeak(pools []k0rdent.ClusterTypeNodePool, counts map[string]int, host string, cluster, hosts bool) int64 {
	var total int64
	for _, p := range pools {
		if cluster {
			total += int64(counts[p.Id])
		}
		if hosts {
			total += int64(hostPoolCount(p, host))
		}
	}
	return total
}

func hostPoolCount(p k0rdent.ClusterTypeNodePool, host string) int {
	if p.Id == host {
		return max(1, poolMinimum(p))
	}
	return poolDefault(p)
}

// PlanPoolWalkthrough computes the peak of separate baseline and metadata
// applies. Growth releases any extra node in the second pool first.
func PlanPoolWalkthrough(pools []k0rdent.ClusterTypeNodePool, cluster, hosts bool, budget int64) PoolWalkthroughLayout {
	pools = sortedPools(pools)
	counts, host := baselinePools(pools)
	layout := PoolWalkthroughLayout{Baseline: baselinePeak(pools, counts, host, cluster, hosts)}
	if !cluster {
		layout.Skip = "cluster build is off"
		if hosts && groupCanGrow(pools, host) {
			layout.Baseline++
		}
		return layout
	}
	base := baselinePeak(pools, counts, host, true, false)
	choosePrimary(&layout, pools, counts, base, budget)
	if layout.Primary == "" {
		layout.Skip = "no worker-role pool can run a node within its bounds and project quota"
		return layout
	}
	// Naming the control plane mustn't increase the catalog reservation.
	for _, p := range pools {
		if p.Role == k0rdent.NodePoolRoleControlPlane && poolDefault(p) >= 1 && poolMinimum(p) <= 1 && poolFits(p, 1) {
			layout.Control = p.Id
		}
	}
	chooseSecondary(&layout, pools, counts, budget)
	return layout
}

func groupCanGrow(pools []k0rdent.ClusterTypeNodePool, host string) bool {
	for _, p := range pools {
		if p.Id == host {
			return poolFits(p, hostPoolCount(p, host)+1)
		}
	}
	return false
}

func choosePrimary(l *PoolWalkthroughLayout, pools []k0rdent.ClusterTypeNodePool, counts map[string]int, base, budget int64) {
	for _, p := range pools {
		if p.Role != k0rdent.NodePoolRoleWorker {
			continue
		}
		initial := max(1, counts[p.Id])
		create := base + int64(initial-counts[p.Id])
		if !poolFits(p, initial) || create > budget {
			continue
		}
		if l.Primary == "" {
			setPrimary(l, p.Id, initial, create)
		}
		if poolFits(p, initial+1) && create+1 <= budget {
			setPrimary(l, p.Id, initial, create)
			l.Grown, l.Grow, l.GrowSkip = initial+1, create+1, ""
			return
		}
	}
}

func setPrimary(l *PoolWalkthroughLayout, id string, initial int, create int64) {
	l.Primary, l.Initial, l.Create = id, initial, create
	l.GrowSkip = fmt.Sprintf("worker pool %s cannot grow within its bounds and project quota", id)
}

func chooseSecondary(l *PoolWalkthroughLayout, pools []k0rdent.ClusterTypeNodePool, counts map[string]int, budget int64) {
	for _, p := range pools {
		if p.Role != k0rdent.NodePoolRoleWorker || p.Id == l.Primary {
			continue
		}
		initial := max(1, counts[p.Id])
		create := l.Create + int64(initial-counts[p.Id])
		if !poolFits(p, initial) || create > budget {
			continue
		}
		l.Secondary, l.Second, l.SecondMinimum, l.Create = p.Id, initial, counts[p.Id], create
		return
	}
}

func sortedPools(pools []k0rdent.ClusterTypeNodePool) []k0rdent.ClusterTypeNodePool {
	return slices.SortedFunc(slices.Values(pools), func(a, b k0rdent.ClusterTypeNodePool) int { return cmp.Compare(a.Id, b.Id) })
}

func baselineNeedsFallback(pools []k0rdent.ClusterTypeNodePool, host string) bool {
	for _, p := range pools {
		if p.Role == k0rdent.NodePoolRoleWorker {
			return p.Id != host
		}
	}
	return true
}
