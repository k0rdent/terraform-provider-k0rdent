package peering

import (
	"context"
	"iter"
	"net/http"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

// ListOperation names the listVPCPeerings operation used for retry decisions
// and error reporting.
const ListOperation = "listVPCPeerings"

// DecodeListPage rejects a reply without its required peering array.
func DecodeListPage(answer behavior.Response) (k0rdent.VPCPeeringPage, error) {
	page, err := behavior.Decode[k0rdent.VPCPeeringPage](answer, ListOperation, http.StatusOK)
	if err != nil || page.Peerings != nil {
		return page, err
	}
	failure := k0rdent.NewAPIError(answer.HTTP, answer.Body)
	failure.Operation = ListOperation
	failure.Message = "response is missing required array peerings"
	return k0rdent.VPCPeeringPage{}, failure
}

// ListItems walks the peering pages under a local VPC and yields one row at a
// time. It stops with ErrPageLimit once maxPages is spent or when the server
// reports an error.
func ListItems(ctx context.Context, params *k0rdent.ListVPCPeeringsParams, maxPages int, fetch func(context.Context, *k0rdent.ListVPCPeeringsParams) (k0rdent.VPCPeeringPage, error)) iter.Seq2[k0rdent.VPCPeering, error] {
	var query k0rdent.ListVPCPeeringsParams
	if params != nil {
		query = *params
	}
	var start string
	if query.PageToken != nil {
		start = *query.PageToken
	}
	return behavior.CursorItemsWithBudget(ctx, start, maxPages, func(ctx context.Context, cursor string) ([]k0rdent.VPCPeering, string, error) {
		next := query
		if cursor != start || query.PageToken != nil {
			next.PageToken = &cursor
		}
		page, err := fetch(ctx, &next)
		var after string
		if page.NextPageToken != nil {
			after = *page.NextPageToken
		}
		return page.Peerings, after, err
	})
}
