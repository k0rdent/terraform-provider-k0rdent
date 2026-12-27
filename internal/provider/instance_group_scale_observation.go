package provider

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"maps"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/instancegroup"
)

type groupPoolObservation struct {
	UID, MachineType string
	Desired, Held    int64
	Observed         bool
}

type groupScaleObservation struct {
	UID, Revision, Reason string
	Pools                 map[string]groupPoolObservation
	Config                [sha256.Size]byte
}

// Observe the complete settled group. An incomplete response cannot authorize a
// correction or establish the peers protected by a named shrink.
func observeGroupScale(group *instancegroup.Group) (groupScaleObservation, bool) {
	if !isSettledGroupScale(group) {
		return groupScaleObservation{}, false
	}
	return snapshotGroupScale(group)
}

func isSettledGroupScale(group *instancegroup.Group) bool {
	return group != nil && stateString(group.State) == string(k0rdent.InstanceGroupStateActive) && deref(group.ExecutionId) == ""
}

func snapshotGroupScale(group *instancegroup.Group) (groupScaleObservation, bool) {
	if group == nil || group.Uid == nil || group.UpdatedAt == nil || group.NodePools == nil {
		return groupScaleObservation{}, false
	}
	config, err := groupScaleConfig(group)
	if err != nil {
		return groupScaleObservation{}, false
	}
	out := groupScaleObservation{
		UID: uidOf(group.Uid), Revision: group.UpdatedAt.UTC().Format(time.RFC3339Nano),
		Reason: reasonString(group.StateReason), Config: config, Pools: make(map[string]groupPoolObservation, len(group.NodePools)),
	}
	for _, pool := range group.NodePools {
		held, ok := pool.HeldCount()
		if _, duplicate := out.Pools[pool.NodePool]; duplicate || pool.NodePool == "" || pool.DesiredCount < 0 {
			return groupScaleObservation{}, false
		}
		out.Pools[pool.NodePool] = groupPoolObservation{UID: uidOf(pool.Id), MachineType: deref(pool.MachineType), Desired: pool.DesiredCount, Held: held, Observed: ok}
	}
	return out, true
}

// A count correction changes desired counts and updatedAt. The rest of the
// group's configuration must match the failed observation.
func groupScaleConfig(group *instancegroup.Group) ([sha256.Size]byte, error) {
	config := *group
	config.NodePools = nil
	config.UpdatedAt, config.ProgressUpdatedAt = nil, nil
	config.State, config.StateReason, config.StateMessage, config.StatusReason = nil, nil, nil, nil
	config.ExecutionId = nil
	raw, err := json.Marshal(config)
	if err != nil {
		return [sha256.Size]byte{}, err
	}
	return sha256.Sum256(raw), nil
}

func (o groupScaleObservation) matches(live groupScaleObservation) bool {
	return o.Revision == live.Revision && o.sameCounts(live)
}

func (o groupScaleObservation) sameCounts(live groupScaleObservation) bool {
	return o.sameUID(live) && o.Reason == live.Reason && o.Config == live.Config && maps.Equal(o.Pools, live.Pools)
}

func (o groupScaleObservation) sameUID(live groupScaleObservation) bool {
	return o.UID != "" && o.UID == live.UID
}

func (o groupScaleObservation) atOrAfter(revision string) bool {
	if revision == "" || o.Revision == revision {
		return true
	}
	a, errA := time.Parse(time.RFC3339Nano, o.Revision)
	b, errB := time.Parse(time.RFC3339Nano, revision)
	return errA == nil && errB == nil && a.After(b)
}

type groupScaleAdmission struct {
	Execution, Revision string
}

func (a groupScaleAdmission) matches(group *instancegroup.Group, before, live groupScaleObservation) bool {
	if !live.atOrAfter(before.Revision) || !live.atOrAfter(a.Revision) {
		return false
	}
	if stateString(group.State) == string(k0rdent.InstanceGroupStateUpdating) {
		execution := deref(group.ExecutionId)
		return execution != "" && (a.Execution == "" || execution == a.Execution)
	}
	return isSettledGroupScale(group)
}

func (o groupScaleObservation) sameGroup(live groupScaleObservation) bool {
	if !o.sameUID(live) || o.Config != live.Config || len(o.Pools) != len(live.Pools) {
		return false
	}
	for id, before := range o.Pools {
		if after, ok := live.Pools[id]; !ok || before.UID != after.UID || before.MachineType != after.MachineType {
			return false
		}
	}
	return true
}

var errGroupScaleChanged = errors.New("the instance group's identity, operation, or settled counts changed")

func verifyGroupScaleObservation(held deleteIdentity, execution string, group *instancegroup.Group) error {
	if group == nil || group.Id != held.id || held.uid == "" || held.uid != uidOf(group.Uid) {
		return errGroupScaleChanged
	}
	if got := deref(group.ExecutionId); got != execution && (got != "" || stateString(group.State) == string(k0rdent.InstanceGroupStateUpdating)) {
		return errGroupScaleChanged
	}
	return nil
}

// Write responses may omit live counts. Pin an execution only when the
// response identifies this group and the desired targets. The next GET still
// has to verify the full snapshot before any further write or retirement.
func groupScaleAccepted(held deleteIdentity, group *instancegroup.Group, targets map[string]int64) groupScaleAdmission {
	if group == nil || !heldGroupAnswered(held, group) ||
		stateString(group.State) != string(k0rdent.InstanceGroupStateUpdating) || deref(group.ExecutionId) == "" {
		return groupScaleAdmission{}
	}
	desired := group.DesiredPoolSizes()
	for id, size := range targets {
		if current, ok := desired[id]; !ok || current != size {
			return groupScaleAdmission{}
		}
	}
	admission := groupScaleAdmission{Execution: *group.ExecutionId}
	if group.UpdatedAt != nil {
		admission.Revision = group.UpdatedAt.UTC().Format(time.RFC3339Nano)
	}
	return admission
}

// heldGroupAnswered reports whether group carries the held ID and UID. The
// UID is converted only for a group with the held ID.
func heldGroupAnswered(held deleteIdentity, group *instancegroup.Group) bool {
	return group.Id == held.id && uidOf(group.Uid) == held.uid
}
