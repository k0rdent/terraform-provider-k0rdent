package provider

// exists records that a replacement's new ID is already on the platform.
func (p *plannedIDs) exists(id plannedID) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.live == nil {
		p.live = map[plannedID]bool{}
	}
	p.live[id] = true
}

// unrefreshedExchange is openExchange for a walk that refreshed none of the
// rows. Terraform then doesn't show the provider a tainted row at all. An ID at
// the end that the platform already has can be that row's, so the IDs may go
// round. A new ID at the end is no exchange.
func (p *plannedIDs) unrefreshedExchange() []plannedID {
	p.mu.Lock()
	defer p.mu.Unlock()
	passedOn := make(map[plannedID]bool, len(p.next))
	for _, next := range p.next {
		passedOn[next] = true
	}
	for first := range p.next {
		if passedOn[first] || !p.use(first).fresh {
			continue
		}
		ids := []plannedID{first}
		for next, found := p.next[first]; found && len(ids) <= len(p.next); next, found = p.next[next] {
			ids = append(ids, next)
		}
		if p.live[ids[len(ids)-1]] && !p.refreshedAny(ids[:len(ids)-1]) {
			return ids
		}
	}
	return nil
}

// refreshedAny reports whether this walk refreshed a row that holds one of ids.
func (p *plannedIDs) refreshedAny(ids []plannedID) bool {
	for _, id := range ids {
		if use := p.byID[id]; use == nil || use.uid == "" || p.rows[use.uid] == nil || p.rows[use.uid].read > 0 {
			return true
		}
	}
	return false
}
