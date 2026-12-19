package fake

func (c *cluster) controlPlanePoolID() string {
	for _, pool := range c.ct.pools {
		if pool.role == controlPlane {
			return pool.id
		}
	}
	return ""
}

func (c *cluster) admitsControlPlaneScale(current, target, pools int) bool {
	if !c.standalone || pools != 1 || current < 2 {
		return false
	}
	if current%2 == 0 {
		return target == current+1
	}
	return target == current-1 || target > current && target%2 == 1
}

// refusesControlPlaneGrowth limits the worker scale fixtures to worker pools.
// The 422 is a fixture guard, not platform behavior: the contract keeps an
// unjoined control-plane node for repair and never refuses this growth.
func (c *cluster) refusesControlPlaneGrowth(controlPlane, id string, current, target int) bool {
	return controlPlane == id && target > current && carriesWorkerScaleMarker(c.displayName)
}

func carriesWorkerScaleMarker(name *string) bool {
	for _, marker := range []string{scaleNoneJoined, scaleNotReady, scalePartialTimeout, scalePartialCancel, scaleRefusedUnchanged} {
		if nameCarries(name, marker) {
			return true
		}
	}
	return false
}

func (c *cluster) settleControlPlaneScale(o *objects, id string) error {
	if c.targets[id] < c.pools[id] && !c.canRemoveControlPlaneMachine(o, id) {
		c.state = "active"
		c.stateMessage = "Scale-down refused, nothing changed: removal requires one marked machine, a ready newest machine and quorum."
		c.targets = nil
		return c.finish("failed")
	}
	return c.complete(o)
}

func (c *cluster) canRemoveControlPlaneMachine(o *objects, id string) bool {
	marked, healthy := 0, 0
	var newest fakeInstance
	for _, machine := range c.instances(o) {
		if machine.pool != id {
			continue
		}
		if newest.id == "" || machine.slot > newest.slot {
			newest = machine
		}
		switch {
		case c.markedMachines[machine.id]:
			marked++
		case c.removalPriority(o, machine) == "2":
			healthy++
		}
	}
	if newest.id == "" {
		return false
	}
	// A deletion mark does not affect readiness.
	newestReady := !newest.degraded && (newest.powerError != "" ||
		(o.power[newest.id].action != "powerOff" && o.power[newest.id].action != "gracefulShutdown"))
	return newestReady && marked == 1 && healthy >= c.targets[id]/2+1
}
