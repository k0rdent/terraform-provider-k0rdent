package addresspool

import (
	"context"
	"net/http"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

// Operations calls the address pool API. Wire carries the authenticated
// transport and Policy sets the retry budget for reads.
type Operations struct {
	Wire   k0rdent.ClientInterface
	Policy behavior.RetryPolicy
}

var poolRoute = k0rdent.Operations["getAddressPool"].Route()

// Reference identifies an address pool by region and ID.
type Reference struct{ Region, ID string }

// ParseReference reads the region and ID from a pool self link. It reports false
// when the link does not address an address pool.
func ParseReference(link string) (Reference, bool) {
	params, ok := poolRoute.Params(link)
	if !ok {
		return Reference{}, false
	}
	return Reference{Region: params["region"], ID: params["id"]}, true
}

// ResolveReference accepts either a pool self link or a bare pool ID, and uses
// the given region for an ID.
func ResolveReference(region, ref string) Reference {
	if parsed, ok := ParseReference(ref); ok {
		return parsed
	}
	return Reference{Region: region, ID: ref}
}

// GetAddressPool checks the pool ID and any recognizable self link.
func (r Operations) GetAddressPool(ctx context.Context, region, id string, edits ...k0rdent.RequestEditorFn) (*k0rdent.AddressPool, behavior.Response, error) {
	const operation = "getAddressPool"
	answer, err := behavior.Exchange(ctx, r.Policy, http.MethodGet, operation, func(ctx context.Context) (*http.Response, error) {
		return r.Wire.GetAddressPool(ctx, region, id, edits...)
	})
	if err != nil {
		return nil, answer, err
	}
	pool, err := behavior.Decode[k0rdent.AddressPool](answer, operation, http.StatusOK)
	if err != nil {
		return nil, behavior.Response{}, err
	}
	target := Reference{Region: region, ID: id}
	if !target.matches(pool) {
		return nil, behavior.Response{}, poolError(answer, operation, "response identifies a different address pool or region")
	}
	return &pool, answer, nil
}

// ListAddressPools returns one page of pools. It reports an *APIError when the
// page omits the required array, mixes paging styles, or holds a pool whose ID
// or region contradicts the request. Nil params asks for the API defaults.
func (r Operations) ListAddressPools(ctx context.Context, region string, params *k0rdent.ListAddressPoolsParams, edits ...k0rdent.RequestEditorFn) (k0rdent.AddressPoolPage, error) {
	const operation = "listAddressPools"
	answer, err := behavior.Send(ctx, r.Policy, http.MethodGet, operation, func(ctx context.Context) (*http.Response, error) {
		return r.Wire.ListAddressPools(ctx, region, params, edits...)
	})
	if err != nil {
		return k0rdent.AddressPoolPage{}, err
	}
	page, err := behavior.Decode[k0rdent.AddressPoolPage](answer, operation, http.StatusOK)
	if err != nil {
		return k0rdent.AddressPoolPage{}, err
	}
	if problem := addressPoolPageProblem(page, params); problem != "" {
		return k0rdent.AddressPoolPage{}, poolError(answer, operation, problem)
	}
	target := Reference{Region: region}
	for _, pool := range page.AddressPools {
		if !target.matches(pool) {
			return k0rdent.AddressPoolPage{}, poolError(answer, operation, "response contains an address pool with a conflicting ID or region")
		}
	}
	return page, nil
}

func addressPoolPageProblem(page k0rdent.AddressPoolPage, params *k0rdent.ListAddressPoolsParams) string {
	if page.AddressPools == nil {
		return "response is missing required array addressPools"
	}
	if params == nil {
		params = &k0rdent.ListAddressPoolsParams{}
	}
	request := behavior.Paging{Offset: params.Offset, Limit: params.Limit, PageToken: params.PageToken, PageSize: params.PageSize}
	paging := behavior.Page[k0rdent.AddressPool]{Offset: page.Offset, Limit: page.Limit, Total: page.TotalCount, NextToken: page.NextPageToken}
	return paging.PagingProblem(request, params.IncludeTotal)
}

func (p Reference) matches(pool k0rdent.AddressPool) bool {
	if pool.Id != nil && *pool.Id != "" {
		if p.ID != "" && p.ID != *pool.Id {
			return false
		}
		p.ID = *pool.Id
	}
	if pool.SelfLink == nil {
		return true
	}
	link, known := ParseReference(*pool.SelfLink)
	return !known || (p.Region == link.Region && (p.ID == "" || p.ID == link.ID))
}

func poolError(answer behavior.Response, operation, message string) *k0rdent.APIError {
	failure := k0rdent.NewAPIErrorForOperation(answer.HTTP, answer.Body, operation)
	failure.Message = message
	return failure
}
