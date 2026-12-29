package provider

import "sync"

// plannedShrinks stores planned node removals by region, project, and cluster
// ID. When a replacement deletes the old cluster first, the provider needs
// those counts to plan the create during apply.
type plannedShrinks struct{ byCluster sync.Map }

func (p *plannedShrinks) keep(cluster, shrink string) { p.byCluster.Store(cluster, shrink) }

func (p *plannedShrinks) of(cluster string) string {
	kept, found := p.byCluster.Load(cluster)
	if shrink, ok := kept.(string); found && ok {
		return shrink
	}
	return ""
}
