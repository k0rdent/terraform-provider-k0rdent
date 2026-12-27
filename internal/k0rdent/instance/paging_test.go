package instance_test

import (
	"context"
	"errors"
	"math"
	"slices"
	"strconv"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/instance"
)

func TestItemsHonorsMaxIntPageBudget(t *testing.T) {
	calls := 0
	rows := instance.Items(t.Context(), nil, math.MaxInt, func(_ context.Context, _ *k0rdent.ListInstancesParams) (instance.Page, error) {
		calls++
		if calls == 1200 {
			return instance.Page{Instances: []instance.Observation{}}, nil
		}
		next := "cursor-" + strconv.Itoa(calls)
		page := instance.Page{Instances: []instance.Observation{}}
		page.NextPageToken = &next
		return page, nil
	})
	var failure error
	for _, err := range rows {
		if err != nil {
			failure = err
		}
	}
	if failure != nil || calls != 1200 {
		t.Fatalf("valid 1200-page walk fetched %d pages and returned %v", calls, failure)
	}
}

func TestItemsRetainsFiltersAndResetsPageLimit(t *testing.T) {
	const group = "workers"
	params := &k0rdent.ListInstancesParams{InstanceGroupId: new(group), PageSize: new(200)}
	var requests []string
	items := instance.Items(t.Context(), params, 2, func(_ context.Context, query *k0rdent.ListInstancesParams) (instance.Page, error) {
		if query.InstanceGroupId == nil || *query.InstanceGroupId != group || query.PageSize == nil || *query.PageSize != 200 {
			t.Fatalf("request lost its filter or page size: %+v", query)
		}
		if query.PageToken == nil {
			requests = append(requests, "first")
			page := instance.Page{Instances: []instance.Observation{}}
			page.NextPageToken = new("second")
			return page, nil
		}
		requests = append(requests, *query.PageToken)
		var host instance.Observation
		host.Id = new("host")
		page := instance.Page{Instances: []instance.Observation{host}}
		page.NextPageToken = new("third")
		return page, nil
	})
	for range 2 {
		requests = nil
		var hosts []string
		var failure error
		for host, err := range items {
			if err != nil {
				failure = err
				continue
			}
			if host.Id == nil {
				t.Fatal("iterator yielded a host without its ID")
			}
			hosts = append(hosts, *host.Id)
		}
		if !slices.Equal(requests, []string{"first", "second"}) || !slices.Equal(hosts, []string{"host"}) || !errors.Is(failure, instance.ErrPageLimit) {
			t.Fatalf("requests = %v, hosts = %v, error = %v", requests, hosts, failure)
		}
	}
	if params.PageToken != nil {
		t.Fatalf("iterator changed the caller's cursor to %v", *params.PageToken)
	}
}

func TestCatalogChecksTheReportedStateAcrossPages(t *testing.T) {
	const requested = "active"
	group, pool := "workers", "default"
	filter := instance.CatalogFilter{InstanceGroup: &group, NodePool: &pool, State: requested}
	var cursors []string
	rows := filter.Items(t.Context(), 10, 2, func(_ context.Context, query *k0rdent.ListInstancesParams) (instance.Page, error) {
		if query.PageSize == nil || *query.PageSize != 10 ||
			query.InstanceGroupId == nil || *query.InstanceGroupId != group ||
			query.NodePool == nil || *query.NodePool != pool ||
			query.InStates == nil || !slices.Equal(*query.InStates, []k0rdent.ListInstancesParamsInStates{requested}) {
			t.Fatalf("unexpected catalog query: %+v", query)
		}
		if query.PageToken == nil {
			cursors = append(cursors, "")
			unreported := k0rdent.Instance{Id: new("unreported")}
			wrong := k0rdent.Instance{Id: new("wrong"), State: new(k0rdent.InstanceState("deleted"))}
			page := instance.Page{Instances: []instance.Observation{instance.FromWire(unreported), instance.FromWire(wrong)}}
			page.NextPageToken = new("second")
			return page, nil
		}
		cursors = append(cursors, *query.PageToken)
		match := k0rdent.Instance{Id: new("match"), State: new(k0rdent.InstanceState(requested))}
		return instance.Page{Instances: []instance.Observation{instance.FromWire(match)}}, nil
	})
	var ids []string
	for host, err := range rows {
		if err != nil {
			t.Fatal(err)
		}
		if host.Id == nil {
			t.Fatal("catalog returned a host with no ID")
		}
		ids = append(ids, *host.Id)
	}
	if !slices.Equal(cursors, []string{"", "second"}) || !slices.Equal(ids, []string{"match"}) {
		t.Fatalf("requested cursors %v and returned hosts %v", cursors, ids)
	}
}

func TestCollectByIDKeepsServiceOrderWithinEqualIDs(t *testing.T) {
	var filter instance.CatalogFilter
	requests := 0
	items := filter.Items(t.Context(), 3, 2, func(_ context.Context, query *k0rdent.ListInstancesParams) (instance.Page, error) {
		requests++
		if query.PageToken == nil {
			page := instance.Page{Instances: []instance.Observation{
				instance.FromWire(k0rdent.Instance{Id: new("z"), Hostname: new("z-host")}),
				instance.FromWire(k0rdent.Instance{Hostname: new("no-id")}),
				instance.FromWire(k0rdent.Instance{Id: new("b"), Hostname: new("first-b")}),
			}}
			page.NextPageToken = new("second")
			return page, nil
		}
		return instance.Page{Instances: []instance.Observation{
			instance.FromWire(k0rdent.Instance{Id: new("b"), Hostname: new("second-b")}),
			instance.FromWire(k0rdent.Instance{Id: new(""), Hostname: new("empty-id")}),
			instance.FromWire(k0rdent.Instance{Id: new("a"), Hostname: new("a-host")}),
		}}, nil
	})
	type hostSummary struct {
		id   string
		name *string
	}
	hosts, err := instance.CollectByID(items, func(host instance.Observation) hostSummary {
		var id string
		if host.Id != nil {
			id = *host.Id
		}
		return hostSummary{id: id, name: host.Hostname}
	}, func(host hostSummary) string { return host.id })
	if err != nil || requests != 2 {
		t.Fatalf("requests = %d, error = %v", requests, err)
	}
	var names []string
	for _, host := range hosts {
		if host.name == nil {
			t.Fatal("catalog did not retain the hostname")
		}
		names = append(names, *host.name)
	}
	want := []string{"no-id", "empty-id", "a-host", "first-b", "second-b", "z-host"}
	if !slices.Equal(names, want) {
		t.Fatalf("catalog order = %v, want %v", names, want)
	}
}

func TestCollectByIDDiscardsPartialWalkOnFailure(t *testing.T) {
	failure := errors.New("could not read the second page")
	var filter instance.CatalogFilter
	items := filter.Items(t.Context(), 2, 2, func(_ context.Context, query *k0rdent.ListInstancesParams) (instance.Page, error) {
		if query.PageToken != nil {
			return instance.Page{}, failure
		}
		page := instance.Page{Instances: []instance.Observation{instance.FromWire(k0rdent.Instance{Id: new("visible")})}}
		page.NextPageToken = new("second")
		return page, nil
	})
	hosts, err := instance.CollectByID(items, func(host instance.Observation) string { return *host.Id }, func(id string) string { return id })
	if hosts != nil || !errors.Is(err, failure) {
		t.Fatalf("hosts = %+v, error = %v", hosts, err)
	}
}
