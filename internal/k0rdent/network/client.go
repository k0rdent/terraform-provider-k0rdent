package network

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"iter"
	"net/http"
	"slices"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/fabric"
)

// Client reads and writes networks through a generated wire client and applies
// its policy to every attempt.
type Client struct {
	wire   k0rdent.ClientInterface
	policy behavior.RetryPolicy
}

// New builds a client for the endpoint with the default retry policy and the
// given options. The returned client reflects whatever Connect returned, so a
// caller must check the error before using it.
func New(endpoint string, options ...k0rdent.Option) (Client, error) {
	policy := behavior.DefaultRetryPolicy()
	wire, policy, err := behavior.Connect(endpoint, policy, options...)
	return FromClient(wire, policy), err
}

// FromClient reuses transport and credentials. A zero policy delegates retries and timeouts to that transport.
func FromClient(wire k0rdent.ClientInterface, policy behavior.RetryPolicy) Client {
	return Client{wire: wire, policy: policy}
}

// CreateNetwork encodes the request, takes the expected scope from its fabric
// kind, and sends it. A reply for another network, scope, or fabric kind is
// refused.
func (c Client) CreateNetwork(ctx context.Context, region, project string, body k0rdent.NetworkCreateRequest) (behavior.Result[Network], error) {
	const operation = "createNetwork"
	payload, err := body.MarshalJSON()
	if err != nil {
		return behavior.Result[Network]{}, k0rdent.NewRequestError(operation, fmt.Errorf("encode request: %w", err))
	}
	scope, err := fabric.ScopeOfNetworkCreate(region, project, payload)
	if err != nil {
		return behavior.Result[Network]{}, k0rdent.NewRequestError(operation, err)
	}
	return c.receiveNetwork(ctx, scope, http.MethodPost, operation, http.StatusCreated, func(ctx context.Context) (*http.Response, error) {
		return c.wire.CreateNetworkWithBody(ctx, region, project, "application/json", bytes.NewReader(payload))
	})
}

// GetNetwork reads one network and refuses a reply for another network, region,
// project, or fabric kind.
func (c Client) GetNetwork(ctx context.Context, region, project, id string) (behavior.Result[Network], error) {
	scope := fabric.NetworkScope{Region: region, Project: project, ID: id}
	return c.receiveNetwork(ctx, scope, http.MethodGet, "getNetwork", http.StatusOK, func(ctx context.Context) (*http.Response, error) {
		return c.wire.GetNetwork(ctx, region, project, id)
	})
}

// Catalog checks inventory scope and retains unreadable rows for callers to report.
type Catalog struct{ Client }

// ListNetworks reads one page of the network inventory and checks each row's
// scope, keeping rows it could not read for the caller to report.
func (c Catalog) ListNetworks(ctx context.Context, region, project string, params *k0rdent.ListNetworksParams) (fabric.InventoryPage[CatalogEntry], error) {
	query := fabric.InventoryQuery{Region: region, Project: project, Params: params}
	return fabric.ReadNetworkInventory(ctx, c.policy, query,
		func(row *CatalogEntry) (string, *string, bool) { return row.ID, row.SelfLink, row.Err == nil },
		func(ctx context.Context) (*http.Response, error) {
			return c.wire.ListNetworks(ctx, region, project, params)
		})
}

// CatalogReader reads one page of the network catalog with the caller's paging
// parameters.
type CatalogReader func(context.Context, *k0rdent.ListNetworksParams) (fabric.InventoryPage[CatalogEntry], error)

// All keeps the service order and returns the last walk if the catalog keeps changing.
func (read CatalogReader) All(ctx context.Context, size, maxPages, attempts int) ([]CatalogEntry, bool, error) {
	return behavior.ReadStableOffsetPages(size, maxPages, attempts,
		func(row CatalogEntry) string { return row.ID },
		func(offset, limit int32) (behavior.OffsetPage[CatalogEntry], error) {
			page, err := read(ctx, &k0rdent.ListNetworksParams{Offset: &offset, Limit: &limit})
			return behavior.OffsetPage[CatalogEntry]{Items: page.Networks, Total: page.TotalCount}, err
		})
}

// SelectCatalogByID checks every row before filtering and ordering the slice in place.
func SelectCatalogByID(rows []CatalogEntry, tenantOnly bool) ([]CatalogEntry, error) {
	for _, row := range rows {
		if row.Err != nil {
			return nil, row.Err
		}
	}
	if tenantOnly {
		rows = slices.DeleteFunc(rows, func(row CatalogEntry) bool { return row.ClusterID != nil })
	}
	slices.SortStableFunc(rows, func(a, b CatalogEntry) int { return cmp.Compare(a.ID, b.ID) })
	return rows, nil
}

// UpdateNetwork sends the update and refuses a reply for another network or
// scope.
func (c Client) UpdateNetwork(ctx context.Context, region, project, id string, body k0rdent.NetworkUpdateRequest) (behavior.Result[Network], error) {
	scope := fabric.NetworkScope{Region: region, Project: project, ID: id}
	return c.receiveNetwork(ctx, scope, http.MethodPatch, "updateNetwork", http.StatusOK, func(ctx context.Context) (*http.Response, error) {
		return c.wire.UpdateNetwork(ctx, region, project, id, body)
	})
}

func (c Client) receiveNetwork(ctx context.Context, scope fabric.NetworkScope, method, operation string, status int,
	send func(context.Context) (*http.Response, error)) (behavior.Result[Network], error) {
	result, err := behavior.Receive[Network](ctx, c.policy, method, operation, status, send)
	if err != nil {
		return result, err
	}
	value := result.Value
	if err := scope.Check(value.ID, value.Type, value.SelfLink, result.Answer.HTTP, operation); err != nil {
		return behavior.Result[Network]{}, err
	}
	return result, nil
}

// DeleteNetwork sends the delete and requires a 204 reply, returning the HTTP
// answer with any refusal error.
func (c Client) DeleteNetwork(ctx context.Context, region, project, id string) (behavior.Response, error) {
	const operation = "deleteNetwork"
	answer, err := behavior.Exchange(ctx, c.policy, http.MethodDelete, operation, func(ctx context.Context) (*http.Response, error) {
		return c.wire.DeleteNetwork(ctx, region, project, id)
	})
	if err == nil {
		err = behavior.ExpectStatus(answer, operation, http.StatusNoContent)
	}
	return answer, err
}

// ListNetworks reads one page and checks every row's scope, returning the page
// with the HTTP answer.
func (c Client) ListNetworks(ctx context.Context, region, project string, params *k0rdent.ListNetworksParams) (behavior.Result[Page], error) {
	const operation = "listNetworks"
	result, err := behavior.Receive[Page](ctx, c.policy, http.MethodGet, operation, http.StatusOK, func(ctx context.Context) (*http.Response, error) {
		return c.wire.ListNetworks(ctx, region, project, params)
	})
	if err != nil {
		return result, err
	}
	scope := fabric.NetworkScope{Region: region, Project: project}
	for _, item := range result.Value.Networks {
		if err := scope.Check(item.ID, item.Type, item.SelfLink, result.Answer.HTTP, operation); err != nil {
			return behavior.Result[Page]{}, err
		}
	}
	return result, nil
}

// AllNetworks walks the pages in the caller's paging style and yields every
// network in service order.
func (c Client) AllNetworks(ctx context.Context, region, project string, params *k0rdent.ListNetworksParams) iter.Seq2[Network, error] {
	var query k0rdent.ListNetworksParams
	if params != nil {
		query = *params
	}
	paging := behavior.Paging{Offset: query.Offset, Limit: query.Limit, PageToken: query.PageToken, PageSize: query.PageSize}
	return behavior.PageItems(ctx, paging, func(ctx context.Context, position behavior.Paging) (behavior.Page[Network], error) {
		next := query
		next.Offset, next.Limit = position.Offset, position.Limit
		next.PageToken, next.PageSize = position.PageToken, position.PageSize
		result, err := c.ListNetworks(ctx, region, project, &next)
		if err != nil {
			return behavior.Page[Network]{}, err
		}
		page := result.Value
		return behavior.Page[Network]{
			Items: page.Networks, Offset: page.Offset, Limit: page.Limit,
			Total: page.TotalCount, NextToken: page.NextPageToken,
		}, nil
	})
}

// WaitForNetwork polls at interval until the network is active or failed, the
// context ends, or a read reports it missing, and returns the last observed
// network. A non-positive interval is an error.
func (c Client) WaitForNetwork(ctx context.Context, region, project, id string, interval time.Duration) (Network, error) {
	return c.wait(ctx, region, project, id, interval, false)
}

// WaitForNetworkDeletion polls at interval until a read reports the network is
// missing, the network fails, or the context ends. A non-positive interval is an
// error.
func (c Client) WaitForNetworkDeletion(ctx context.Context, region, project, id string, interval time.Duration) error {
	_, err := c.wait(ctx, region, project, id, interval, true)
	return err
}

func (c Client) wait(ctx context.Context, region, project, id string, interval time.Duration, deleting bool) (Network, error) {
	options := behavior.WaitOptions{
		Interval: interval, Deleting: deleting,
		Success: []string{string(k0rdent.NetworkEVPNStateActive)},
		Failure: []string{string(k0rdent.NetworkEVPNStateFailed)},
	}
	return behavior.Wait(ctx, id, options, func(ctx context.Context) (Network, string, error) {
		result, err := c.GetNetwork(ctx, region, project, id)
		if err != nil {
			return Network{}, "", err
		}
		return result.Value, result.Value.State, nil
	})
}
