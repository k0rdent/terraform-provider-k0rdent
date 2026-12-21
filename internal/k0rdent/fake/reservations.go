package fake

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
)

// A type backed by simulated hosts reserves each pool independently.
func reserveClusterTypes(catalog []fakeClusterType, types string) error {
	if types == "" {
		return nil
	}
	for _, id := range strings.Split(types, ",") {
		found := false
		for i := range catalog {
			if catalog[i].id == id {
				catalog[i].reservesPools = true
				found = true
			}
		}
		if !found {
			return fmt.Errorf("unknown reserved cluster type %q", id)
		}
	}
	return nil
}

// The API keeps the last reservation ID after a scale to zero. A new
// cluster with the same name has a different UID and gets a new reservation.
func (c *cluster) reserveJoinedPools() {
	if !c.ct.reservesPools {
		return
	}
	for id, count := range c.pools {
		if count > 0 && c.reservations[id] == "" {
			if c.reservations == nil {
				c.reservations = make(map[string]string)
			}
			c.reservations[id] = uidFor(scope{regionOf(c.clusterType), c.project}, "cluster-reservation", c.uid+"/"+id)
		}
	}
}

func (c *cluster) instances(o *objects) []fakeInstance {
	instances := instancesFor(o, c.instanceOwner(), c.pools)
	for i := range instances {
		instances[i].reservation = c.reservations[instances[i].pool]
	}
	return instances
}

// removeScaleDownVictims mirrors the workflow's priority using the fake's
// machine IDs and allocation order for Machine names and creation times.
func (c *cluster) removeScaleDownVictims(o *objects) {
	for pool, target := range c.targets {
		remove := c.pools[pool] - target
		if remove <= 0 {
			continue
		}
		var members []fakeInstance
		for _, in := range c.instances(o) {
			if in.pool == pool {
				members = append(members, in)
			}
		}
		slices.SortFunc(members, func(a, b fakeInstance) int {
			return cmp.Or(cmp.Compare(c.removalPriority(o, a), c.removalPriority(o, b)), cmp.Compare(b.slot, a.slot))
		})
		if c.poolSlots == nil {
			c.poolSlots = make(map[string]poolAllocation)
		}
		survivors := members[remove:]
		slots := make([]int, 0, len(survivors))
		for _, in := range survivors {
			slots = append(slots, in.slot)
		}
		slices.Sort(slots)
		prior := c.poolSlots[pool]
		next := max(prior.next, poolSlot(prior, c.pools[pool]-1)+1)
		c.poolSlots[pool] = poolAllocation{survivors: slots, next: next}
		for _, in := range members[:remove] {
			delete(o.power, in.id)
			delete(c.markedMachines, in.id)
		}
	}
}

func (c *cluster) removalPriority(o *objects, in fakeInstance) string {
	if c.markedMachines[in.id] {
		return "0" + in.id
	}
	if in.degraded || (in.powerError == "" && slices.Contains([]string{"powerOff", "gracefulShutdown"}, o.power[in.id].action)) {
		return "1"
	}
	return "2"
}
