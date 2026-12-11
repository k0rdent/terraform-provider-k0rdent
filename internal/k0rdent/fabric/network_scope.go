package fabric

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

var networkRoute = k0rdent.Operations["getNetwork"].Route()

// NetworkScope is the region, project, network ID, and fabric kind a response
// must agree with.
type NetworkScope struct {
	Region, Project, ID, Kind string
}

// ScopeOfNetworkCreate reads the network ID and fabric kind from an encoded
// create request so a response can be checked against them. It fails when the
// payload is not JSON or names no known fabric kind.
func ScopeOfNetworkCreate(region, project string, payload []byte) (NetworkScope, error) {
	var fields struct {
		ID   string `json:"id"`
		Kind string `json:"type"`
	}
	if err := json.Unmarshal(payload, &fields); err != nil {
		return NetworkScope{}, fmt.Errorf("read network request identity: %w", err)
	}
	switch fields.Kind {
	case KindEVPN, KindInfiniBand, KindNVLink:
		return NetworkScope{Region: region, Project: project, ID: fields.ID, Kind: fields.Kind}, nil
	default:
		return NetworkScope{}, fmt.Errorf("invalid network kind %q", fields.Kind)
	}
}

type networkScopeError struct{ *k0rdent.APIError }

// Unwrap exposes the API error that reports the scope mismatch.
func (e *networkScopeError) Unwrap() error { return e.APIError }

// IsNetworkScopeMismatch reports whether err was reported by NetworkScope.Check.
func IsNetworkScopeMismatch(err error) bool {
	var mismatch *networkScopeError
	return errors.As(err, &mismatch)
}

// Check verifies any reported identity, recognizable self link, and expected fabric kind.
func (s NetworkScope) Check(id, kind string, link *string, response *http.Response, operation string) error {
	var message string
	switch {
	case s.Kind != "" && kind != "" && s.Kind != kind:
		message = "response identifies a different network fabric kind"
	case s.ID != "" && id != "" && s.ID != id, s.conflictsWithLink(id, link):
		message = "response identifies a different network, region, or project"
	default:
		return nil
	}
	failure := k0rdent.NewAPIError(response, nil)
	failure.Operation = operation
	failure.Message = message
	return &networkScopeError{failure}
}

func (s NetworkScope) conflictsWithLink(id string, link *string) bool {
	if link == nil {
		return false
	}
	if s.ID == "" {
		s.ID = id
	}
	path, known := networkRoute.Params(*link)
	return known && (path["region"] != s.Region || path["project"] != s.Project || (s.ID != "" && path["id"] != s.ID))
}

type networkPageFields k0rdent.NetworkPage

// InventoryPage is one page of decoded network rows with its paging metadata.
type InventoryPage[Row any] struct {
	networkPageFields

	Networks []Row `json:"networks"`
}

// InventoryQuery describes a network inventory read: the region and project that
// rows are scoped to, the paging parameters, and whether a reply must carry the
// networks array even when paging would not otherwise require it.
type InventoryQuery struct {
	Region, Project string
	Params          *k0rdent.ListNetworksParams
	RequireComplete bool
}

// ReadNetworkInventory decodes scoped rows into the requested model. The
// identity function reports when the decoded row retained its identity fields.
// Older servers can omit the array on an empty first page.
func ReadNetworkInventory[Row any](ctx context.Context, policy behavior.RetryPolicy, query InventoryQuery,
	identity func(*Row) (string, *string, bool),
	send func(context.Context) (*http.Response, error)) (InventoryPage[Row], error) {
	const operation = "listNetworks"
	answer, err := behavior.Send(ctx, policy, http.MethodGet, operation, send)
	if err != nil {
		return InventoryPage[Row]{}, err
	}
	page, err := behavior.Decode[InventoryPage[json.RawMessage]](answer, operation, http.StatusOK)
	if err != nil {
		return InventoryPage[Row]{}, err
	}
	if problem := inventoryPageProblem(page, query.Params, query.RequireComplete); problem != "" {
		failure := k0rdent.NewAPIErrorForOperation(answer.HTTP, nil, operation)
		failure.Message = problem
		return InventoryPage[Row]{}, failure
	}
	scope := NetworkScope{Region: query.Region, Project: query.Project}
	result := InventoryPage[Row]{networkPageFields: page.networkPageFields}
	if page.Networks != nil {
		result.Networks = make([]Row, len(page.Networks))
	}
	unreadable := false
	for i, row := range page.Networks {
		decodeErr := json.Unmarshal(row, &result.Networks[i])
		unreadable = unreadable || decodeErr != nil
		id, link := inventoryIdentity(row, &result.Networks[i], decodeErr, identity)
		if err := scope.Check(id, "", link, answer.HTTP, operation); err != nil {
			return InventoryPage[Row]{}, err
		}
	}
	if unreadable {
		failure := k0rdent.NewAPIErrorForOperation(answer.HTTP, nil, operation)
		failure.Message = "response contains an unreadable network"
		return InventoryPage[Row]{}, failure
	}
	return result, nil
}

func inventoryIdentity[Row any](raw json.RawMessage, row *Row, decodeErr error, identity func(*Row) (string, *string, bool)) (string, *string) {
	if decodeErr == nil {
		if id, link, ok := identity(row); ok {
			return id, link
		}
	}
	// A row can fail to decode its fabric settings and still identify a different project.
	var wire struct {
		ID       string  `json:"id"`
		SelfLink *string `json:"selfLink"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return "", nil
	}
	return wire.ID, wire.SelfLink
}

func inventoryPageProblem(page InventoryPage[json.RawMessage], params *k0rdent.ListNetworksParams, requireComplete bool) string {
	if params == nil {
		params = &k0rdent.ListNetworksParams{}
	}
	request := behavior.Paging{Offset: params.Offset, Limit: params.Limit, PageToken: params.PageToken, PageSize: params.PageSize}
	paging := behavior.Page[json.RawMessage]{Offset: page.Offset, Limit: page.Limit, Total: page.TotalCount, NextToken: page.NextPageToken}
	if page.Networks == nil && (requireComplete || paging.RequiresCollection(request)) {
		return "response is missing required array networks"
	}
	return paging.PagingProblem(request, params.IncludeTotal)
}
