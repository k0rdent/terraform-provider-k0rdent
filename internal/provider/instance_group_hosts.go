package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/google/uuid"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/instance"
)

func (g heldGroup) verifyPlannedReleaseHosts(ctx context.Context, receipt groupShrinkReceipt, ids []string) error {
	hosts, err := g.listGroupHosts(ctx, receipt.Snapshot)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if hosts[id] != receipt.Removed[id] {
			return errGroupScaleChanged
		}
		if err := g.verifyNamedGroupHost(ctx, hosts, id); err != nil {
			return err
		}
		delete(hosts, id)
	}
	return verifyGroupHostDigest(hosts, receipt.SurvivorDigest, errGroupScaleChanged)
}

func (g heldGroup) listGroupHosts(ctx context.Context, group groupScaleObservation) (map[string]groupHost, error) {
	uid, err := uuid.Parse(g.held.uid)
	if err != nil {
		return nil, errGroupScaleChanged
	}
	page := cappedPager(instancePageSize)
	client := g.r.meta.instanceScope().Client
	params := &k0rdent.ListInstancesParams{InstanceGroupId: &g.held.id, InstanceGroupUuid: &uid, PageSize: &page.size}
	rows := instance.Items(ctx, params, page.maxPages, func(ctx context.Context, params *k0rdent.ListInstancesParams) (instance.Page, error) {
		return client.ListInstances(ctx, g.target.region, g.target.project, params)
	})

	hosts := map[string]groupHost{}
	for row, err := range rows {
		if err != nil {
			return nil, err
		}
		host, owned := groupHostIdentity(row, g.held)
		id := deref(row.Id)
		pool, exists := group.Pools[host.Pool]
		if _, duplicate := hosts[id]; !owned || !exists || duplicate || (pool.UID != "" && pool.UID != host.PoolUID) {
			return nil, fmt.Errorf("instance %q does not identify a unique host in this group and pool", id)
		}
		hosts[id] = host
	}
	return hosts, nil
}

func (g heldGroup) verifyNamedGroupHost(ctx context.Context, hosts map[string]groupHost, id string) error {
	expected, found := hosts[id]
	if !found || !instanceIDPattern.MatchString(id) {
		return fmt.Errorf("instance %q is not a member of the identified instance group", id)
	}
	row, err := g.r.meta.instanceScope().Client.GetInstance(ctx, g.target.region, g.target.project, id, nil)
	if err != nil {
		return err
	}
	host, owned := groupHostIdentity(row, g.held)
	if !owned || host != expected {
		return fmt.Errorf("instance %q changed identity, owner, or node pool", id)
	}
	if stateString(row.State) != string(k0rdent.InstanceStateNotProvisioned) {
		return fmt.Errorf("instance %q must be settled not_provisioned before it can be removed", id)
	}
	return nil
}

func (g heldGroup) verifyReleasedGroupHosts(ctx context.Context, receipt groupShrinkReceipt) (bool, error) {
	after := receipt.Snapshot
	if err := g.groupScalePermit(after)(ctx); err != nil {
		return false, err
	}
	hosts, err := g.listGroupHosts(ctx, after)
	if err != nil {
		return false, err
	}
	stillListed := false
	for _, id := range sortedKeys(receipt.Removed) {
		_, found := hosts[id]
		if found && hosts[id] != receipt.Removed[id] {
			return false, errGroupScaleChanged
		}
		stillListed = stillListed || found
		delete(hosts, id)
	}
	if err := verifyGroupHostDigest(hosts, receipt.SurvivorDigest, errors.New("peer instance membership or identity changed during the shrink")); err != nil {
		return false, err
	}
	if stillListed {
		return false, nil
	}
	return g.confirmReleasedHostsAbsent(ctx, sortedKeys(receipt.Removed))
}

func (g heldGroup) confirmReleasedHostsAbsent(ctx context.Context, ids []string) (bool, error) {
	for _, id := range ids {
		_, err := g.r.meta.instanceScope().Client.GetInstanceWithResponse(ctx, g.target.region, g.target.project, id, nil)
		refused, _ := errors.AsType[*k0rdent.APIError](err)
		switch {
		case errors.Is(err, k0rdent.ErrNotFound), refused != nil && refused.StatusCode == http.StatusGone:
		case err != nil:
			return false, err
		default:
			return false, nil
		}
	}
	return true, nil
}
