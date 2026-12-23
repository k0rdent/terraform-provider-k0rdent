package filestore

import (
	"context"
	"errors"
	"net/http"

	"github.com/oapi-codegen/nullable"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

// ShareTypeCatalog reads share types through a generated wire client and applies
// Policy to every attempt.
type ShareTypeCatalog struct {
	Wire   k0rdent.ClientInterface
	Policy behavior.RetryPolicy
}

var shareTypeRoute = k0rdent.Operations["getShareType"].Route()

// GetShareType reads one share type and refuses a reply whose ID is missing or
// names another share type, or whose self link disagrees with the region or ID.
func (c ShareTypeCatalog) GetShareType(ctx context.Context, region, id string, edits ...k0rdent.RequestEditorFn) (k0rdent.ShareType, error) {
	const operation = "getShareType"
	answer, err := behavior.Send(ctx, c.Policy, http.MethodGet, operation, func(ctx context.Context) (*http.Response, error) {
		return c.Wire.GetShareType(ctx, region, id, edits...)
	})
	if err != nil {
		return k0rdent.ShareType{}, err
	}
	row, err := behavior.Decode[k0rdent.ShareType](answer, operation, http.StatusOK)
	if err != nil {
		return k0rdent.ShareType{}, err
	}
	if err := checkShareType(row, answer, operation, region, id); err != nil {
		return k0rdent.ShareType{}, err
	}
	return row, nil
}

// ListShareTypes reads one page in the caller's paging style and refuses a
// continuation cursor on an offset request. The collection may be omitted.
func (c ShareTypeCatalog) ListShareTypes(ctx context.Context, region string, params *k0rdent.ListShareTypesParams, edits ...k0rdent.RequestEditorFn) (k0rdent.ShareTypePage, error) {
	const operation = "listShareTypes"
	query := valueOr(params, k0rdent.ListShareTypesParams{})
	if (query.Offset != nil || query.Limit != nil || query.IncludeTotal != nil) && (query.PageToken != nil || query.PageSize != nil) {
		return k0rdent.ShareTypePage{}, k0rdent.NewRequestError(operation, errors.New("share type paging options mix cursor and offset parameters"))
	}
	answer, err := behavior.Send(ctx, c.Policy, http.MethodGet, operation, func(ctx context.Context) (*http.Response, error) {
		return c.Wire.ListShareTypes(ctx, region, params, edits...)
	})
	if err != nil {
		return k0rdent.ShareTypePage{}, err
	}
	// Track explicit null separately from an omitted collection.
	decoded, err := behavior.Decode[struct {
		k0rdent.ShareTypePage
		Collection nullable.Nullable[[]k0rdent.ShareType] `json:"shareTypes,omitempty"`
	}](answer, operation, http.StatusOK)
	if err != nil {
		return k0rdent.ShareTypePage{}, err
	}
	page := decoded.ShareTypePage
	paging := behavior.Paging{Offset: query.Offset, Limit: query.Limit}
	paged := behavior.Page[k0rdent.ShareType]{NextToken: page.NextPageToken}
	if problem := paged.PagingProblem(paging, query.IncludeTotal); problem != "" {
		return k0rdent.ShareTypePage{}, k0rdent.NewAPIErrorWithMessage(answer.HTTP, answer.Body, operation, problem)
	}
	if decoded.Collection.IsNull() {
		return k0rdent.ShareTypePage{}, k0rdent.NewAPIErrorWithMessage(answer.HTTP, answer.Body, operation, "response shareTypes must be an array")
	}
	rows, err := decoded.Collection.Get()
	if err == nil {
		page.ShareTypes = &rows
	}
	for _, row := range rows {
		if err := checkShareType(row, answer, operation, region, ""); err != nil {
			return k0rdent.ShareTypePage{}, err
		}
	}
	return page, nil
}

func checkShareType(row k0rdent.ShareType, answer behavior.Response, operation, region, expectedID string) error {
	switch {
	case row.Id == nil || *row.Id == "":
		return k0rdent.NewAPIErrorWithMessage(answer.HTTP, answer.Body, operation, "response contains a share type without an ID")
	case expectedID != "" && *row.Id != expectedID:
		return k0rdent.NewAPIErrorWithMessage(answer.HTTP, answer.Body, operation, "response identifies a different share type")
	case row.SelfLink == nil:
		return nil
	}
	link, known := shareTypeRoute.Params(*row.SelfLink)
	if known && (link["region"] != region || link["id"] != *row.Id) {
		return k0rdent.NewAPIErrorWithMessage(answer.HTTP, answer.Body, operation, "share type self link disagrees with its region or ID")
	}
	return nil
}
