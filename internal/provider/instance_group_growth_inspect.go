package provider

import (
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/instancegroup"
)

// inspect recognizes an operation from live evidence alone. Apply and refresh
// use this same transition function. A zero Stage means verified completion.
func (c groupGrowthReceipt) inspect(held deleteIdentity, group *instancegroup.Group) (groupGrowthReceipt, error) {
	live, ok := snapshotGroupScale(group)
	if !ok || !c.matchesGrowthGroup(held, group.Id, live) {
		if c.ResendRefused {
			return c, errGroupGrowthResendRefused
		}
		return c, errGroupScaleChanged
	}
	if c.ResendRefused {
		return c.inspectRefusedGrowth(group, live)
	}
	active := isSettledGroupScale(group)
	switch c.Stage {
	case scaleRequested, scaleFollowOnRequested:
		return c.inspectRequestedGrowth(group, live, active)
	case scaleCorrected:
		if active && c.Before.matches(live) {
			return c, nil
		}
	case scaleSettledShort, scaleCorrectionRequested:
		if active && c.Before.matches(live) {
			return c, nil
		}
		expected, _ := c.correction()
		if active && live.atOrAfter(expected.Revision) && expected.sameCounts(live) {
			return groupGrowthReceipt{Stage: scaleCorrected, Before: live, Targets: c.Targets}, nil
		}
	}
	return c, errGroupScaleChanged
}

func (c groupGrowthReceipt) matchesGrowthGroup(held deleteIdentity, id string, live groupScaleObservation) bool {
	return held.identifies(id, live.UID) && c.Before.sameGroup(live) && len(c.Targets) > 0
}

// A refused resend can still reach the target. Read an updating group
// without adopting an execution, then require the recorded ID for a short result.
func (c groupGrowthReceipt) inspectRefusedGrowth(group *instancegroup.Group, live groupScaleObservation) (groupGrowthReceipt, error) {
	state := stateString(group.State)
	active := state == string(k0rdent.InstanceGroupStateActive)
	if (!active && state != string(k0rdent.InstanceGroupStateUpdating)) ||
		!live.atOrAfter(c.Before.Revision) || !live.atOrAfter(c.Admission.Revision) {
		return c, errGroupGrowthResendRefused
	}
	short, err := c.compareRequestedGrowthPools(live, active)
	if err != nil {
		return c, errGroupGrowthResendRefused
	}
	if !active {
		return c, nil
	}
	if !short {
		return groupGrowthReceipt{}, nil
	}
	execution := deref(group.ExecutionId)
	if execution == "" || execution != c.Admission.Execution || live.Reason == "" {
		return c, errGroupGrowthResendRefused
	}
	return groupGrowthReceipt{Stage: scaleSettledShort, Before: live, Targets: c.Targets}, nil
}

func (c groupGrowthReceipt) waitingForGrowth(group *instancegroup.Group) bool {
	return c.Admission.Execution != "" ||
		(c.ResendRefused && stateString(group.State) == string(k0rdent.InstanceGroupStateUpdating))
}

func (c groupGrowthReceipt) inspectRequestedGrowth(group *instancegroup.Group, live groupScaleObservation, active bool) (groupGrowthReceipt, error) {
	if active && c.Admission.Execution == "" && c.Before.matches(live) {
		return c, nil
	}
	if !c.Admission.matches(group, c.Before, live) {
		return c, errGroupScaleChanged
	}
	short, err := c.compareRequestedGrowthPools(live, active)
	if err != nil {
		return c, err
	}
	if !active {
		c.Admission = groupScaleAdmission{Execution: deref(group.ExecutionId), Revision: live.Revision}
		return c, nil
	}
	if !short {
		return groupGrowthReceipt{}, nil
	}
	if live.Reason == "" {
		return c, errGroupScaleChanged
	}
	return groupGrowthReceipt{Stage: scaleSettledShort, Before: live, Targets: c.Targets}, nil
}

func (c groupGrowthReceipt) compareRequestedGrowthPools(live groupScaleObservation, active bool) (short bool, err error) {
	for id, before := range c.Before.Pools {
		after := live.Pools[id]
		target, growing := c.Targets[id]
		if !growing {
			if before.Desired != after.Desired || ((active || after.Observed) && before != after) {
				return false, errGroupScaleChanged
			}
			continue
		}
		if !matchesGrowingPool(before, after, target, active) {
			return false, errGroupScaleChanged
		}
		short = short || after.Held < target
	}
	return short, nil
}

func matchesGrowingPool(before, after groupPoolObservation, target int64, active bool) bool {
	settledBefore := before.Observed && before.Held == before.Desired
	if !settledBefore || after.Desired != target || (active && !after.Observed) {
		return false
	}
	return !after.Observed || (after.Held >= before.Held && after.Held <= target)
}
