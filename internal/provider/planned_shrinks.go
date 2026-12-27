package provider

import "sync"

// plannedShrinks has what the plan showed for the clusters that this provider
// process deletes in the first half of a replacement, by project and ID. The
// apply plans the second half when the old cluster is gone.
type plannedShrinks struct{ byCluster sync.Map }

func (p *plannedShrinks) keep(cluster, shrink string) { p.byCluster.Store(cluster, shrink) }

func (p *plannedShrinks) of(cluster string) string {
	kept, found := p.byCluster.Load(cluster)
	if shrink, ok := kept.(string); found && ok {
		return shrink
	}
	return ""
}
