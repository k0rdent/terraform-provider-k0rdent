package provider

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/instance"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/instancegroup"
)

type groupHost struct {
	UID, Pool, PoolUID string
}

// groupShrinkReceipt records release progress and the original host membership.
//
//	Stage               Evidence                                    Verified exit
//	release-planned     Starting snapshot, targets, host proof     Apply rechecks ownership and peers before requesting release.
//	release-requested   Same proof plus admission when known        Updating at target: pin execution and wait on apply.
//	                                                                Active at target: record release-verifying.
//	release-verifying   Settled snapshot and original host proof    Verify surviving peers and 404/410 for each named host.
//	verified release    Membership and settled counts agree          Retire on apply or refresh.
type groupShrinkReceipt struct {
	Stage          groupScaleStage
	Snapshot       groupScaleObservation
	Wanted         map[string]int64
	Expected       map[string]int64
	Removed        map[string]groupHost
	SurvivorDigest string
	Admission      groupScaleAdmission
}

var groupShrinkKey = privateKey[groupShrinkReceipt]{name: "instance_group_release", what: "the instance group release receipt"}

func groupHostDigest(hosts map[string]groupHost) (string, error) {
	// JSON sorts the instance IDs and encodes all the identity fields.
	raw, err := json.Marshal(hosts)
	if err != nil {
		return "", fmt.Errorf("encode instance group host identities: %w", err)
	}
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:]), nil
}

func verifyGroupHostDigest(hosts map[string]groupHost, expected string, mismatch error) error {
	digest, err := groupHostDigest(hosts)
	if err != nil {
		return err
	}
	if digest != expected {
		return mismatch
	}
	return nil
}

func (c *groupShrinkReceipt) UnmarshalJSON(data []byte) error {
	// Saved plans and interrupted applies can carry the original survivor map.
	type receipt groupShrinkReceipt
	wire := struct {
		*receipt
		Survivors map[string]groupHost
	}{receipt: (*receipt)(c)}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	if c.SurvivorDigest == "" && wire.Survivors != nil {
		var err error
		c.SurvivorDigest, err = groupHostDigest(wire.Survivors)
		return err
	}
	return nil
}

func (c groupShrinkReceipt) selected(ids map[string]string) bool {
	for id, host := range c.Removed {
		if ids[id] != host.Pool {
			return false
		}
	}
	return len(c.Removed) != 0
}

func storeNamedGroupShrink(ctx context.Context, private privateWriter, receipt groupShrinkReceipt) error {
	if diags := groupShrinkKey.set(context.WithoutCancel(ctx), private, receipt); diags.HasError() {
		return errors.New(diags.Errors()[0].Detail())
	}
	return nil
}

func (c groupShrinkReceipt) inspect(held deleteIdentity, group *instancegroup.Group) (groupShrinkReceipt, error) {
	live, ok := snapshotGroupScale(group)
	if !ok || group.Id != held.id || live.UID != held.uid || !c.Snapshot.sameGroup(live) {
		return c, errGroupScaleChanged
	}
	active := isSettledGroupScale(group)
	switch c.Stage {
	case scaleReleasePlanned:
		if active && c.Snapshot.matches(live) {
			return c, nil
		}
		// Reapplying the saved plan can lose the receipt written by apply.
		// Its host membership proof still allows read-only verification of the release.
		c.Stage = scaleReleaseRequested
		fallthrough
	case scaleReleaseRequested:
		return c.inspectRequestedRelease(group, live, active)
	case scaleReleaseVerifying:
		if active && c.Snapshot.matches(live) {
			return c, nil
		}
	}
	return c, errGroupScaleChanged
}

func (c groupShrinkReceipt) inspectRequestedRelease(group *instancegroup.Group, live groupScaleObservation, active bool) (groupShrinkReceipt, error) {
	if active && c.Admission.Execution == "" && c.Snapshot.matches(live) {
		return c, nil
	}
	if !c.Admission.matches(group, c.Snapshot, live) {
		return c, errGroupScaleChanged
	}
	if active {
		if settledPoolSizes(live, c.Expected) {
			c.Stage, c.Snapshot = scaleReleaseVerifying, live
			c.Admission, c.Expected = groupScaleAdmission{}, nil
			return c, nil
		}
		return c, errGroupScaleChanged
	}
	if err := c.compareReleasingPools(live); err != nil {
		return c, err
	}
	c.Admission = groupScaleAdmission{Execution: deref(group.ExecutionId), Revision: live.Revision}
	return c, nil
}

func (c groupShrinkReceipt) compareReleasingPools(live groupScaleObservation) error {
	for id, before := range c.Snapshot.Pools {
		after := live.Pools[id]
		want, ok := c.Expected[id]
		if !ok || after.Desired != want || (after.Observed && (after.Held < want || after.Held > before.Held)) {
			return errGroupScaleChanged
		}
	}
	return nil
}

func groupHostIdentity(row instance.Observation, held deleteIdentity) (groupHost, bool) {
	host := groupHost{UID: uidOf(row.Uid), Pool: deref(row.NodePool), PoolUID: uidOf(row.NodePoolUuid)}
	if !hostInHeldGroup(row, held) {
		return host, false
	}
	return host, host.UID != "" && host.Pool != "" && instanceIDEncodesUID(deref(row.Id), host.UID)
}

// hostInHeldGroup reports a host row that belongs to the held group and to
// no cluster. The group UID is converted only for a row with the held ID.
func hostInHeldGroup(row instance.Observation, held deleteIdentity) bool {
	return deref(row.InstanceGroupId) == held.id && uidOf(row.InstanceGroupUuid) == held.uid && row.ClusterId == nil && row.ClusterUuid == nil
}

// instanceIDEncodesUID reports whether an instance ID is the one the
// platform derives from the instance UID, which proves the row's identity.
func instanceIDEncodesUID(id, uid string) bool {
	return id == "inst-"+strings.ReplaceAll(uid, "-", "")
}

func groupHostCounts(hosts map[string]groupHost) map[string]int64 {
	counts := map[string]int64{}
	for _, host := range hosts {
		counts[host.Pool]++
	}
	return counts
}

func namedShrinkCounts(before groupScaleObservation, hosts, survivors map[string]groupHost, want map[string]int64) (map[string]int64, error) {
	initial, remaining := groupHostCounts(hosts), groupHostCounts(survivors)
	expected := make(map[string]int64, len(before.Pools))
	for id, pool := range before.Pools {
		size, configured := want[id]
		if !configured {
			size = pool.Desired
		}
		if size != remaining[id] || pool.Desired != pool.Held || pool.Held != initial[id] || (!pool.Observed && pool.Desired != 0) {
			return nil, fmt.Errorf("pool %q must be settled and configured for exactly its %d retained hosts", id, remaining[id])
		}
		expected[id] = size
	}
	for id := range want {
		if _, exists := expected[id]; !exists {
			return nil, fmt.Errorf("the group has no pool %q", id)
		}
	}
	return expected, nil
}

func settledPoolSizes(group groupScaleObservation, sizes map[string]int64) bool {
	for id, size := range sizes {
		pool, ok := group.Pools[id]
		if !ok || pool.Desired != size || pool.Held != size {
			return false
		}
	}
	return true
}
