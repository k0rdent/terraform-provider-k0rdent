package instance_test

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/instance"
)

func TestCatalogSkipsConflictingOwnersAndPools(t *testing.T) {
	t.Parallel()
	uid := uuid.MustParse("11111111-0000-4000-8000-000000000001")
	for _, tc := range []struct {
		name   string
		filter instance.CatalogFilter
		match  k0rdent.Instance
		wrong  k0rdent.Instance
	}{
		{"pool", instance.CatalogFilter{ClusterUID: &uid, NodePool: new("gpu")}, k0rdent.Instance{ClusterUuid: &uid, NodePool: new("gpu")}, k0rdent.Instance{ClusterUuid: &uid, NodePool: new("cpu")}},
		{"group", instance.CatalogFilter{InstanceGroup: new("train")}, k0rdent.Instance{InstanceGroupId: new("train")}, k0rdent.Instance{InstanceGroupId: new("other")}},
		{"cluster instead of group", instance.CatalogFilter{InstanceGroup: new("train")}, k0rdent.Instance{InstanceGroupId: new("train")}, k0rdent.Instance{ClusterUuid: &uid}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.match.Id = new("keep")
			tc.wrong.Id = new("skip")
			var pages int
			items := tc.filter.Items(t.Context(), 1, 3, func(_ context.Context, query *k0rdent.ListInstancesParams) (instance.Page, error) {
				pages++
				if pages == 1 {
					page := instance.Page{Instances: []instance.Observation{instance.FromWire(tc.wrong)}}
					page.NextPageToken = new("next")
					return page, nil
				}
				if pages != 2 || query.PageToken == nil || *query.PageToken != "next" {
					t.Fatal("missing continuation")
				}
				return instance.Page{Instances: []instance.Observation{instance.FromWire(tc.match)}}, nil
			})
			var ids []string
			for row, err := range items {
				if err != nil {
					t.Fatal(err)
				}
				ids = append(ids, *row.Id)
			}
			if pages != 2 || len(ids) != 1 || ids[0] != "keep" {
				t.Fatalf("pages %d, returned %v", pages, ids)
			}
		})
	}
}

func TestCatalogFailureDiscardsEarlierRows(t *testing.T) {
	t.Parallel()
	unavailable := errors.New("second page unavailable")
	rows := instance.CatalogFilter{}.Items(t.Context(), 1, 3, func(_ context.Context, q *k0rdent.ListInstancesParams) (instance.Page, error) {
		if q.PageToken != nil {
			return instance.Page{}, unavailable
		}
		page := instance.Page{Instances: []instance.Observation{instance.FromWire(k0rdent.Instance{Id: new("early")})}}
		page.NextPageToken = new("next")
		return page, nil
	})
	ids, err := instance.CollectByID(rows, func(host instance.Observation) string { return *host.Id }, func(id string) string { return id })
	if ids != nil || !errors.Is(err, unavailable) {
		t.Fatalf("partial catalog %v, error %v", ids, err)
	}
}
