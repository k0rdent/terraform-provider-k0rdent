package provider

import "sync"

// plannedShrinks holds a planned decrease when replacement deletes the object
// first. The provider needs that value to plan the create during apply.
type plannedShrinks struct{ byPlace sync.Map }

func (p *plannedShrinks) keep(place, shrink string) { p.byPlace.Store(place, shrink) }

func (p *plannedShrinks) of(place string) string {
	kept, found := p.byPlace.Load(place)
	if shrink, ok := kept.(string); found && ok {
		return shrink
	}
	return ""
}
