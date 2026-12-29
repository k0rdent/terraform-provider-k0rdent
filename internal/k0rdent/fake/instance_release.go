package fake

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
)

// Host states a group's instance reports while nothing runs on it.
const (
	hostDeprovisioning = "deprovisioning"
	hostNotProvisioned = "not_provisioned"
)

// deprovisionInstances removes the workloads from the named hosts but keeps the
// hosts in their pools. The group's updatedAt changes when the operation starts
// and when it finishes.
func (s *state) deprovisionInstances(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Instances []string `json:"instances"`
	}
	if !decode(w, r, &body) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	o := s.in(r)
	g, _, ok := instanceGroupKind.find(w, r, o)
	if !ok {
		return
	}
	named, ok := o.groupMembers(w, g, body.Instances)
	if !ok {
		return
	}
	if g.state != "active" {
		inUse(w, fmt.Sprintf("conflict: instance group %q is in state %s; deprovision requires the settled active state", g.id, g.state))
		return
	}
	for _, in := range named {
		if state := in.state(); state != instanceState && state != "degraded" {
			recordedConflict(w, fmt.Sprintf("conflict: instance %q is %s and cannot be deprovisioned", in.id, state), "")
			return
		}
	}
	accepted := make([]any, 0, len(named))
	for _, in := range named {
		accepted = append(accepted, in.body(o.scope.region, g.project))
	}
	if g.hosts == nil {
		g.hosts = map[string]string{}
	}
	for _, in := range named {
		g.hosts[in.id] = hostDeprovisioning
	}
	g.startUpdate()
	writeJSON(w, http.StatusAccepted, map[string]any{"instances": accepted})
}

// groupMembers resolves the named instances of a group, or answers why it can't.
func (o *objects) groupMembers(w http.ResponseWriter, g *instanceGroup, ids []string) ([]fakeInstance, bool) {
	if len(ids) == 0 || len(ids) > 200 {
		apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT", "name between 1 and 200 instances")
		return nil, false
	}
	named := make([]fakeInstance, 0, len(ids))
	for i, id := range ids {
		if slices.Contains(ids[:i], id) {
			apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT", fmt.Sprintf("instance %q is named more than once", id))
			return nil, false
		}
		in, ok := o.findInstance(w, id)
		if !ok {
			return nil, false
		}
		if in.deleted {
			instanceGone(w, id)
			return nil, false
		}
		if in.owner.cluster || in.owner.uid != g.uid {
			apiError(w, http.StatusNotFound, "NOT_FOUND", fmt.Sprintf("instance %q is not a member of instance group %q", id, g.id))
			return nil, false
		}
		named = append(named, in)
	}
	return named, true
}

// releaseInstances reduces the desired size of each affected pool immediately.
// The named hosts leave their pools when the operation finishes.
func (g *instanceGroup) releaseInstances(w http.ResponseWriter, o *objects, ids []string) bool {
	named, ok := o.groupMembers(w, g, ids)
	if !ok {
		return false
	}
	var refused []string
	for _, in := range named {
		if state := in.state(); state != hostNotProvisioned {
			refused = append(refused, fmt.Sprintf("%s (%s)", in.id, state))
		}
	}
	if len(refused) > 0 {
		message := fmt.Sprintf("instance group %q: only an instance in the not_provisioned state can be removed. Not removable: %s.",
			g.id, strings.Join(refused, ", "))
		errorEnvelope(w, http.StatusConflict, "INSTANCES_NOT_DEPROVISIONED", message,
			[]any{map[string]any{"reason": "INSTANCES_NOT_DEPROVISIONED", "message": message}})
		return false
	}
	leaving := map[string]int32{}
	for _, in := range named {
		leaving[in.pool]++
	}
	for pool, count := range leaving {
		g.pools[pool] = g.held[pool] - count
	}
	g.leaving = named
	g.startUpdate()
	return true
}

func (g *instanceGroup) startUpdate() {
	g.run()
	g.stateReason, g.stateMessage = "", ""
	g.state, g.reads, g.refusals = "updating", 0, 0
}

func (g *instanceGroup) settleHosts(o *objects) {
	for id, state := range g.hosts {
		if state == hostDeprovisioning {
			g.hosts[id] = hostNotProvisioned
		}
	}
	if len(g.leaving) == 0 {
		return
	}
	if g.poolSlots == nil {
		g.poolSlots = map[string]poolAllocation{}
	}
	members := o.instancesOf(g)
	for pool, held := range g.held {
		var kept []int
		var remaining int32
		for _, in := range members {
			if in.pool == pool && !slices.ContainsFunc(g.leaving, func(gone fakeInstance) bool { return gone.id == in.id }) {
				kept = append(kept, in.slot)
				remaining++
			}
		}
		if remaining == held {
			continue
		}
		prior := g.poolSlots[pool]
		g.poolSlots[pool] = poolAllocation{survivors: kept, next: max(prior.next, poolSlot(prior, int(held)-1)+1)}
		g.held[pool] = remaining
		// The API reads an emptied pool's reservation while it's still being
		// released, so it queues one more membership check for the settled group.
		g.recheckMembers = g.recheckMembers || remaining == 0
	}
	for _, in := range g.leaving {
		delete(g.hosts, in.id)
	}
	o.release(g.leaving)
	g.leaving = nil
}

// idleHosts counts the pool's hosts that run nothing, which readyCount leaves out.
func (g *instanceGroup) idleHosts(o *objects, pool string) int32 {
	if len(g.hosts) == 0 {
		return 0
	}
	var idle int32
	for _, in := range o.instancesOf(g) {
		if in.pool == pool && in.hostState != "" {
			idle++
		}
	}
	return idle
}
