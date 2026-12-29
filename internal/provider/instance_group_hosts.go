package provider

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"

	"github.com/google/uuid"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/instance"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/instancegroup"
)

type groupHost struct{ pool, state string }

// releasedHosts holds named hosts by instance ID.
type releasedHosts map[string]groupHost

func (h releasedHosts) inPool(pool string) releasedHosts {
	out := releasedHosts{}
	for id, host := range h {
		if host.pool == pool {
			out[id] = host
		}
	}
	return out
}

func (h releasedHosts) with(more releasedHosts) releasedHosts {
	out := releasedHosts{}
	maps.Copy(out, h)
	maps.Copy(out, more)
	return out
}

func (h releasedHosts) without(gone releasedHosts) releasedHosts {
	out := maps.Clone(h)
	for id := range gone {
		delete(out, id)
	}
	return out
}

func (h releasedHosts) pools() map[string]string {
	out := map[string]string{}
	for id, host := range h {
		out[id] = host.pool
	}
	return out
}

var errReleaseReached = errors.New("the pools already hold the configured number of hosts")

// fits reports whether releasing these hosts leaves each pool at its wanted
// size. It runs before every send, because another caller can resize a pool
// while the provider waits.
func (h releasedHosts) fits(group *instancegroup.Group, want map[string]int64) error {
	waiting := false
	for _, host := range h {
		pool, _ := groupPool(group, host.pool)
		held, known := pool.HeldCount()
		if !known {
			return provisionalFailure{err: errGroupCountsMissing}
		}
		if held == want[host.pool] {
			continue // an earlier send of this release, whose answer was lost
		}
		waiting = true
		if leaving := int64(len(h.inPool(host.pool))); held-leaving != want[host.pool] {
			return fmt.Errorf("pool %q now holds %d hosts, so releasing %d would not leave the configured %d. Plan again",
				host.pool, held, leaving, want[host.pool])
		}
	}
	if !waiting {
		return errReleaseReached
	}
	return nil
}

// checkIdle refuses a host that still runs before the release is sent. The
// platform checks the same when it gets the release.
func (h releasedHosts) checkIdle() error {
	for _, id := range sortedKeys(h) {
		switch state := k0rdent.InstanceState(h[id].state); state {
		case k0rdent.InstanceStateNotProvisioned:
		case k0rdent.InstanceStateDeleting, k0rdent.InstanceStateDeleted, k0rdent.InstanceStateDeprovisioning:
			return fmt.Errorf("instance %q is %q, so it's already on its way out. Nothing was released. "+
				"Wait until it's gone or not_provisioned, then apply again", id, state)
		default:
			return fmt.Errorf("instance %q is %q and must be settled not_provisioned before it can be removed. Nothing was released. "+
				"Deprovision it, then apply again. To keep it, remove its name and set the pool's size to the number of hosts it holds", id, state)
		}
	}
	return nil
}

// presentHosts returns the named hosts in the group. It rejects a host if its
// actual pool differs from the pool specified for it.
func (g heldGroup) presentHosts(ctx context.Context, group *instancegroup.Group, names map[string]string) (releasedHosts, error) {
	if len(names) == 0 {
		return nil, nil
	}
	uid, err := uuid.Parse(g.held.uid)
	if err != nil {
		return nil, errMissingHeldUID(scopedImportID(g.target)("<id>"), "id")
	}
	page := cappedPager(instancePageSize)
	client := g.r.meta.instanceScope().Client
	params := &k0rdent.ListInstancesParams{InstanceGroupId: &g.held.id, InstanceGroupUuid: &uid, PageSize: &page.size}
	rows := instance.Items(ctx, params, page.maxPages, func(ctx context.Context, params *k0rdent.ListInstancesParams) (instance.Page, error) {
		return client.ListInstances(ctx, g.target.region, g.target.project, params)
	})

	present := releasedHosts{}
	for row, err := range rows {
		if err != nil {
			return nil, err
		}
		id := deref(row.Id)
		named, ok := names[id]
		if !ok {
			continue
		}
		pool, exists := groupPool(group, deref(row.NodePool))
		if !exists || !hostInHeldGroup(row, g.held) || !instanceIDEncodesUID(id, uidOf(row.Uid)) ||
			(uidOf(pool.Id) != "" && uidOf(pool.Id) != uidOf(row.NodePoolUuid)) {
			return nil, fmt.Errorf("instance %q does not identify a unique host in this group and pool", id)
		}
		if pool.NodePool != named {
			return nil, fmt.Errorf("instance %q is in pool %q instead of pool %q", id, pool.NodePool, named)
		}
		present[id] = groupHost{pool: named, state: stateString(row.State)}
	}
	return present, nil
}

// hostInHeldGroup reports a host row that belongs to the held group and to
// no cluster. The group UID is converted only for a row with the held ID.
func hostInHeldGroup(row instance.Observation, held deleteIdentity) bool {
	return deref(row.InstanceGroupId) == held.id && uidOf(row.InstanceGroupUuid) == held.uid && row.ClusterId == nil && row.ClusterUuid == nil
}

// instanceIDEncodesUID reports whether an instance ID is the one the
// platform derives from the instance UID, which proves the row's identity.
func instanceIDEncodesUID(id, uid string) bool {
	return uid != "" && id == "inst-"+strings.ReplaceAll(uid, "-", "")
}
