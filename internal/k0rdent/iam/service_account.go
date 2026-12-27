package iam

import (
	"context"
	"net/http"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

type accountFields k0rdent.ServiceAccount
type accountPageFields k0rdent.ServiceAccountPage

// ServiceAccount is a service account with the active credential count the
// server reported.
type ServiceAccount struct {
	accountFields

	// ActiveCredentialCount is nil when the server omits the count.
	ActiveCredentialCount *int64 `json:"activeCredentialCount,omitempty"`
}

// ServiceAccountPage is one page of service accounts.
type ServiceAccountPage struct {
	accountPageFields
	ServiceAccounts []ServiceAccount `json:"serviceAccounts"`
}

// Catalog reads IAM resources through a generated wire client and applies
// Policy to every attempt.
type Catalog struct {
	Wire   k0rdent.ClientInterface
	Policy behavior.RetryPolicy
}

var accountRoute = k0rdent.Operations["getServiceAccount"].Route()

// GetServiceAccount checks the identity and organization reported in a reply.
func (c Catalog) GetServiceAccount(ctx context.Context, org, id string, edits ...k0rdent.RequestEditorFn) (ServiceAccount, error) {
	const operation = "getServiceAccount"
	answer, err := behavior.Send(ctx, c.Policy, http.MethodGet, operation, func(ctx context.Context) (*http.Response, error) {
		return c.Wire.GetServiceAccount(ctx, org, id, edits...)
	})
	if err != nil {
		return ServiceAccount{}, err
	}
	row, err := behavior.Decode[ServiceAccount](answer, operation, http.StatusOK)
	if err != nil {
		return ServiceAccount{}, err
	}
	if conflicts(row.Id, id) || !inOrganization(row, org, id) {
		return ServiceAccount{}, catalogError(answer, operation, "response identifies a different service account or organization")
	}
	return row, nil
}

// ListServiceAccounts reads one page and checks any reported organization
// and scope against the requested catalog.
func (c Catalog) ListServiceAccounts(ctx context.Context, org string, params *k0rdent.ListServiceAccountsParams, edits ...k0rdent.RequestEditorFn) (ServiceAccountPage, error) {
	const operation = "listServiceAccounts"
	answer, err := behavior.Send(ctx, c.Policy, http.MethodGet, operation, func(ctx context.Context) (*http.Response, error) {
		return c.Wire.ListServiceAccounts(ctx, org, params, edits...)
	})
	if err != nil {
		return ServiceAccountPage{}, err
	}
	page, err := behavior.Decode[ServiceAccountPage](answer, operation, http.StatusOK)
	if err != nil {
		return ServiceAccountPage{}, err
	}
	if page.ServiceAccounts == nil {
		return ServiceAccountPage{}, catalogError(answer, operation, "response is missing required array serviceAccounts")
	}
	for _, row := range page.ServiceAccounts {
		if !inOrganization(row, org, row.Id) || !matchesScope(row, params) {
			return ServiceAccountPage{}, catalogError(answer, operation, "response contains a service account outside the requested scope")
		}
	}
	return page, nil
}

// ListServiceAccountCredentials reads one page of credentials and refuses a
// reply that omits the credentials array or holds a credential belonging to
// another service account.
func (c Catalog) ListServiceAccountCredentials(ctx context.Context, org, account string, params *k0rdent.ListServiceAccountCredentialsParams, edits ...k0rdent.RequestEditorFn) (k0rdent.ServiceAccountCredentialPage, error) {
	const operation = "listServiceAccountCredentials"
	answer, err := behavior.Send(ctx, c.Policy, http.MethodGet, operation, func(ctx context.Context) (*http.Response, error) {
		return c.Wire.ListServiceAccountCredentials(ctx, org, account, params, edits...)
	})
	if err != nil {
		return k0rdent.ServiceAccountCredentialPage{}, err
	}
	page, err := behavior.Decode[k0rdent.ServiceAccountCredentialPage](answer, operation, http.StatusOK)
	if err != nil {
		return k0rdent.ServiceAccountCredentialPage{}, err
	}
	if page.Credentials == nil {
		return k0rdent.ServiceAccountCredentialPage{}, catalogError(answer, operation, "response is missing required array credentials")
	}
	for _, row := range page.Credentials {
		if row.ServiceAccountId != nil && conflicts(*row.ServiceAccountId, account) {
			return k0rdent.ServiceAccountCredentialPage{}, catalogError(answer, operation, "response contains a credential belonging to another service account")
		}
	}
	return page, nil
}

func inOrganization(row ServiceAccount, org, id string) bool {
	if row.Scope == k0rdent.ServiceAccountScopeOrganization && conflicts(row.ScopeId, org) {
		return false
	}
	if row.SelfLink != nil {
		if link, ok := accountRoute.Params(*row.SelfLink); ok {
			return link["orgId"] == org && !conflicts(link["id"], id)
		}
	}
	return true
}

func matchesScope(row ServiceAccount, params *k0rdent.ListServiceAccountsParams) bool {
	return params == nil || (!conflicts(string(row.Scope), string(params.Scope)) && !conflicts(row.ScopeId, params.ScopeId))
}

func conflicts(observed, expected string) bool {
	return observed != "" && expected != "" && observed != expected
}

func catalogError(answer behavior.Response, operation, message string) *k0rdent.APIError {
	failure := k0rdent.NewAPIErrorForOperation(answer.HTTP, answer.Body, operation)
	failure.Message = message
	return failure
}
