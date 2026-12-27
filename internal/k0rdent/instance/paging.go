package instance

import (
	"cmp"
	"context"
	"errors"
	"iter"
	"slices"

	"github.com/google/uuid"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

// ErrPageLimit ends a walk at the caller's page limit, and errors.Is reports it.
var ErrPageLimit = errors.New("the instance list exceeded its page limit")

// Items keeps the original filters. A zero page budget uses the shared default.
func Items(ctx context.Context, params *k0rdent.ListInstancesParams, maxPages int,
	fetch func(context.Context, *k0rdent.ListInstancesParams) (Page, error)) iter.Seq2[Observation, error] {
	var query k0rdent.ListInstancesParams
	if params != nil {
		query = *params
	}
	paging := pagingOf(query)
	walk := behavior.PageItemsWithBudget[Observation]
	if query.Offset == nil && query.Limit == nil && query.IncludeTotal == nil {
		walk = behavior.CursorPageItemsWithBudget[Observation]
	}
	sharedBudget := behavior.PageBudgetForLocalLimit(maxPages)
	return func(yield func(Observation, error) bool) {
		pages := 0
		walk(ctx, paging, sharedBudget, func(ctx context.Context, position behavior.Paging) (behavior.Page[Observation], error) {
			if maxPages > 0 && pages == maxPages {
				return behavior.Page[Observation]{}, ErrPageLimit
			}
			pages++
			next := query
			next.Offset, next.PageToken = position.Offset, position.PageToken
			page, err := fetch(ctx, &next)
			return page.pagingPage(), err
		})(yield)
	}
}

// CatalogFilter selects instances by owner, node pool and state. A nil field
// and an empty state apply no filter.
type CatalogFilter struct {
	ClusterUID    *uuid.UUID
	InstanceGroup *string
	NodePool      *string
	State         string
}

// Items sends all filters on every page and checks the reported cluster UID
// and state. It skips conflicting group and pool values. A zero page budget uses the shared default.
func (f CatalogFilter) Items(ctx context.Context, pageSize, maxPages int,
	fetch func(context.Context, *k0rdent.ListInstancesParams) (Page, error)) iter.Seq2[Observation, error] {
	params := k0rdent.ListInstancesParams{
		ClusterUuid: f.ClusterUID, InstanceGroupId: f.InstanceGroup,
		NodePool: f.NodePool, PageSize: &pageSize,
	}
	if f.State != "" {
		params.InStates = &[]k0rdent.ListInstancesParamsInStates{k0rdent.ListInstancesParamsInStates(f.State)}
	}
	rows := Items(ctx, &params, maxPages, fetch)
	return func(yield func(Observation, error) bool) {
		for host, err := range rows {
			if err == nil && !f.keeps(host) {
				continue
			}
			if !yield(host, err) {
				return
			}
		}
	}
}

// CollectByID projects every observation and sorts the results by the ID that
// project returns, stopping at the first error.
func CollectByID[T any](items iter.Seq2[Observation, error], project func(Observation) T, id func(T) string) ([]T, error) {
	rows := []T{}
	for host, err := range items {
		if err != nil {
			return nil, err
		}
		rows = append(rows, project(host))
	}
	slices.SortStableFunc(rows, func(a, b T) int {
		return cmp.Compare(id(a), id(b))
	})
	return rows, nil
}

func (f CatalogFilter) keeps(host Observation) bool {
	if f.NodePool != nil && host.NodePool != nil && *f.NodePool != *host.NodePool {
		return false
	}
	if f.InstanceGroup != nil && (host.ClusterUuid != nil || host.ClusterId != nil || (host.InstanceGroupId != nil && *host.InstanceGroupId != *f.InstanceGroup)) {
		return false
	}
	if f.ClusterUID != nil && (host.ClusterUuid == nil || *host.ClusterUuid != *f.ClusterUID) {
		return false
	}
	return f.State == "" || (host.State != nil && string(*host.State) == f.State)
}

func pagingOf(query k0rdent.ListInstancesParams) behavior.Paging {
	return behavior.Paging{Offset: query.Offset, Limit: query.Limit, PageToken: query.PageToken, PageSize: query.PageSize}
}

func (p Page) pagingPage() behavior.Page[Observation] {
	return behavior.Page[Observation]{Items: p.Instances, Offset: p.Offset, Limit: p.Limit, Total: p.TotalCount, NextToken: p.NextPageToken}
}
