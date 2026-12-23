package provider

import "sync"

// heldPlans counts, for each ID in state, the rows this provider read and the
// plans it made for the ID. Terraform plans a tainted row as a create and
// doesn't name its address, so the counts are what tells its replacement from
// a create at a second address.
type heldPlans struct {
	mu   sync.Mutex
	byID map[string]*heldPlan
}

type heldPlan struct{ read, kept, created int }

func (p *heldPlans) update(id string, change func(*heldPlan)) (second bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.byID == nil {
		p.byID = map[string]*heldPlan{}
	}
	if p.byID[id] == nil {
		p.byID[id] = &heldPlan{}
	}
	plan := p.byID[id]
	change(plan)
	return plan.created > 0 && plan.kept+plan.created > plan.read
}

func (p *heldPlans) read(id string) { p.update(id, func(h *heldPlan) { h.read++ }) }
func (p *heldPlans) keep(id string) (second bool) {
	return p.update(id, func(h *heldPlan) { h.kept++ })
}
func (p *heldPlans) create(id string) (second bool) {
	return p.update(id, func(h *heldPlan) { h.created++ })
}

// place counts a plan that leaves one address at an explicit ID, which has
// room for one address.
func (p *heldPlans) place(slot string, creates bool) (second bool) {
	return p.update(slot, func(h *heldPlan) {
		h.read = 1
		if creates {
			h.created++
		} else {
			h.kept++
		}
	})
}

// reuses reports whether a create was planned with an ID held in state.
func (p *heldPlans) reuses(id string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.byID[id] != nil && p.byID[id].created > 0
}
