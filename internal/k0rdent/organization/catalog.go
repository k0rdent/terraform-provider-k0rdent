package organization

import (
	"context"
	"net/http"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

// Catalog reads organizations through a shared wire client. Wire carries the
// transport and Policy decides which failures are retried.
type Catalog struct {
	Wire   k0rdent.ClientInterface
	Policy behavior.RetryPolicy
}

const getOperation = "getOrganization"

var detailRoute = k0rdent.Operations[getOperation].Route()

// GetOrganization checks the ID reported by the detail response.
func (c Catalog) GetOrganization(ctx context.Context, id string, edits ...k0rdent.RequestEditorFn) (k0rdent.OrganizationDetail, error) {
	answer, err := behavior.Send(ctx, c.Policy, http.MethodGet, getOperation, func(ctx context.Context) (*http.Response, error) {
		return c.Wire.GetOrganization(ctx, id, edits...)
	})
	if err != nil {
		return k0rdent.OrganizationDetail{}, err
	}
	observed, err := behavior.Decode[k0rdent.OrganizationDetail](answer, getOperation, http.StatusOK)
	if err != nil {
		return k0rdent.OrganizationDetail{}, err
	}
	if disagrees(observed.Id, id) || !linkMatches(observed.SelfLink, id) {
		return k0rdent.OrganizationDetail{}, identityError(answer, getOperation)
	}
	return observed, nil
}

// ListOrganizations reads one page. A row may expose only its identity
// when the caller lacks permission to read organization settings.
func (c Catalog) ListOrganizations(ctx context.Context, params *k0rdent.ListOrganizationsParams, edits ...k0rdent.RequestEditorFn) (k0rdent.OrganizationPage, error) {
	const operation = "listOrganizations"
	answer, err := behavior.Send(ctx, c.Policy, http.MethodGet, operation, func(ctx context.Context) (*http.Response, error) {
		return c.Wire.ListOrganizations(ctx, params, edits...)
	})
	if err != nil {
		return k0rdent.OrganizationPage{}, err
	}
	page, err := behavior.Decode[k0rdent.OrganizationPage](answer, operation, http.StatusOK)
	if err != nil || page.Organizations == nil {
		return page, err
	}
	for _, row := range *page.Organizations {
		if row.Id != nil && !linkMatches(row.SelfLink, *row.Id) {
			return k0rdent.OrganizationPage{}, identityError(answer, operation)
		}
	}
	return page, nil
}

func disagrees(reported *string, expected string) bool {
	return reported != nil && *reported != "" && expected != "" && *reported != expected
}

func linkMatches(link *string, id string) bool {
	if link == nil || id == "" {
		return true
	}
	ref, known := detailRoute.Params(*link)
	return !known || ref["id"] == id
}

func identityError(answer behavior.Response, operation string) *k0rdent.APIError {
	failure := k0rdent.NewAPIErrorForOperation(answer.HTTP, answer.Body, operation)
	failure.Message = "response identifies a different organization"
	return failure
}
