package provider

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/filestore"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/instancegroup"
)

// Project deletion needs a total even on an empty first page. The offset
// walker checks that the distinct holdings reach the same total across pages.
func holdingPage[T any](offset, limit int32, got behavior.Page[T], id func(T) string, err error) (page[T], error) {
	if err != nil {
		return page[T]{}, err
	}
	switch {
	case got.NextToken != nil:
		return page[T]{}, errors.New("the server returned a cursor for an offset request")
	case got.Offset != nil && *got.Offset != offset:
		return page[T]{}, fmt.Errorf("requested offset %d but the server returned offset %d", offset, *got.Offset)
	case got.Limit != nil && *got.Limit != limit:
		return page[T]{}, fmt.Errorf("requested limit %d but the server returned limit %d", limit, *got.Limit)
	case len(got.Items) > int(limit):
		return page[T]{}, errors.New("the page contains more rows than the requested limit")
	case got.Total == nil:
		return page[T]{}, errors.New("the server omitted totalCount from the project inventory")
	case int64(offset)+int64(len(got.Items)) > *got.Total:
		return page[T]{}, errors.New("the page extends beyond the reported totalCount")
	case got.Items == nil && *got.Total > 0:
		return page[T]{}, errors.New("the server reported project holdings without returning the collection array")
	}
	for _, row := range got.Items {
		if strings.TrimSpace(id(row)) == "" {
			return page[T]{}, errors.New("the page contains a holding without an ID")
		}
	}
	return page[T]{items: got.Items, total: got.Total}, nil
}

func listProjectClusters(ctx context.Context, meta *Meta, target clusterTarget, diags *diag.Diagnostics) ([]cluster.Observation, bool) {
	client := meta.clusterScope().Client
	id := func(c cluster.Observation) string { return c.Id }
	return listByOffset(diags, "clusters", id,
		func(offset, limit int32) (page[cluster.Observation], error) {
			result, err := client.ListClusters(ctx, target.region, target.project,
				&k0rdent.ListClustersParams{Offset: &offset, Limit: &limit, IncludeTotal: new(true)})
			got := result.Value
			return holdingPage(offset, limit, behavior.Page[cluster.Observation]{
				Items: got.Clusters, Offset: got.Offset, Limit: got.Limit, Total: got.TotalCount, NextToken: got.NextPageToken,
			}, id, err)
		})
}

func listProjectInstanceGroups(ctx context.Context, meta *Meta, target clusterTarget, diags *diag.Diagnostics) ([]instancegroup.Group, bool) {
	client := meta.instanceGroupScope().Client
	id := func(g instancegroup.Group) string { return g.Id }
	return listByOffset(diags, "instance groups", id,
		func(offset, limit int32) (page[instancegroup.Group], error) {
			got, err := client.ListInstanceGroups(ctx, target.region, target.project,
				&k0rdent.ListInstanceGroupsParams{Offset: &offset, Limit: &limit, IncludeTotal: new(true)})
			return holdingPage(offset, limit, behavior.Page[instancegroup.Group]{
				Items: got.InstanceGroups, Offset: got.Offset, Limit: got.Limit, Total: got.TotalCount, NextToken: got.NextPageToken,
			}, id, err)
		})
}

func listProjectFileStores(ctx context.Context, meta *Meta, target clusterTarget, diags *diag.Diagnostics) ([]filestore.FileStore, bool) {
	client := meta.fileStoreScope().Client
	id := func(f filestore.FileStore) string { return f.Id }
	return listByOffset(diags, "file stores", id,
		func(offset, limit int32) (page[filestore.FileStore], error) {
			got, err := client.ListFileStores(ctx, target.region, target.project,
				&k0rdent.ListFileStoresParams{Offset: &offset, Limit: &limit, IncludeTotal: new(true)})
			return holdingPage(offset, limit, behavior.Page[filestore.FileStore]{
				Items: derefOrNil(got.FileStores), Offset: got.Offset, Limit: got.Limit, Total: got.TotalCount, NextToken: got.NextPageToken,
			}, id, err)
		})
}
