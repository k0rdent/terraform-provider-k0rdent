package sdk_test

import (
	"errors"
	"net/http"
	"testing"
	"testing/synctest"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/sdk"
)

func TestServiceAccountCatalogChecksScope(t *testing.T) {
	t.Run("named account", func(t *testing.T) {
		for _, reply := range []string{
			`{"id":"other"}`,
			`{"id":"machine","scope":"organization","scopeId":"another-org"}`,
			`{"id":"machine","scope":"project","scopeId":"project","selfLink":"/v1/regions/global/organizations/another-org/iam/service-accounts/machine"}`,
		} {
			client := serviceAccountReply(t, reply)
			row, err := client.GetServiceAccount(t.Context(), "team", "machine")
			assertServiceAccountError(t, err, "getServiceAccount")
			if row.Id != "" {
				t.Fatalf("read returned %+v", row)
			}
		}
	})
	t.Run("account page", func(t *testing.T) {
		client := serviceAccountReply(t, `{"serviceAccounts":[{"id":"first"},{"id":"other","scope":"project","scopeId":"other"}],"nextPageToken":"more"}`)
		page, err := client.ListServiceAccounts(t.Context(), "team", &k0rdent.ListServiceAccountsParams{
			Scope: k0rdent.ListServiceAccountsParamsScopeProject, ScopeId: "selected",
		})
		assertServiceAccountError(t, err, "listServiceAccounts")
		if page.ServiceAccounts != nil || page.NextPageToken != nil {
			t.Fatalf("list returned %+v", page)
		}
	})
	t.Run("credential page", func(t *testing.T) {
		client := serviceAccountReply(t, `{"credentials":[{"id":"first"},{"id":"other","serviceAccountId":"another"}],"nextPageToken":"more"}`)
		page, err := client.ListServiceAccountCredentials(t.Context(), "team", "machine", nil)
		assertServiceAccountError(t, err, "listServiceAccountCredentials")
		if page.Credentials != nil || page.NextPageToken != nil {
			t.Fatalf("list returned %+v", page)
		}
	})
	t.Run("older credential without a parent", func(t *testing.T) {
		client := serviceAccountReply(t, `{"credentials":[{"id":"first"}]}`)
		page, err := client.ListServiceAccountCredentials(t.Context(), "team", "machine", nil)
		if err != nil || len(page.Credentials) != 1 || page.Credentials[0].ServiceAccountId != nil {
			t.Fatalf("list returned %+v and %v", page, err)
		}
	})
}

func TestServiceAccountCatalogRejectsWrongScopeKind(t *testing.T) {
	client := serviceAccountReply(t, `{"serviceAccounts":[{"id":"other","scope":"project","scopeId":"team"}],"nextPageToken":"more"}`)
	page, err := client.ListServiceAccounts(t.Context(), "team", &k0rdent.ListServiceAccountsParams{
		Scope: k0rdent.ListServiceAccountsParamsScopeOrganization, ScopeId: "team",
	})
	assertServiceAccountError(t, err, "listServiceAccounts")
	if page.ServiceAccounts != nil || page.NextPageToken != nil {
		t.Fatalf("list returned %+v", page)
	}
}

func TestServiceAccountCatalogParsesAbsoluteSelfLink(t *testing.T) {
	client := serviceAccountReply(t, `{"id":"machine","selfLink":"https://api.example.test/v1/regions/global/organizations/another-org/iam/service-accounts/machine"}`)
	row, err := client.GetServiceAccount(t.Context(), "team", "machine")
	assertServiceAccountError(t, err, "getServiceAccount")
	if row.Id != "" {
		t.Fatalf("read returned %+v", row)
	}
}

func serviceAccountReply(t *testing.T, body string) *sdk.Client {
	t.Helper()
	client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(*http.Request) (*http.Response, error) {
		answer := sdkJSONReply(http.StatusOK, body)
		answer.Header.Set("X-Request-Id", "account-catalog")
		return answer, nil
	})))
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func assertServiceAccountError(t *testing.T, err error, operation string) {
	t.Helper()
	failure, ok := errors.AsType[*k0rdent.APIError](err)
	if !ok || failure.StatusCode != http.StatusOK || failure.Operation != operation || failure.RequestID != "account-catalog" {
		t.Fatalf("%s returned %v", operation, err)
	}
}

func TestServiceAccountListRetriesAnUnavailableRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
			calls++
			if req.Method != http.MethodGet || req.URL.Query().Get("pageSize") != "2" {
				t.Fatalf("unexpected account list request %s %s", req.Method, req.URL)
			}
			if calls == 1 {
				return sdkJSONReply(http.StatusServiceUnavailable, `{"message":"temporarily unavailable"}`), nil
			}
			return sdkJSONReply(http.StatusOK, `{"serviceAccounts":[{"id":"machine"}]}`), nil
		})))
		if err != nil {
			t.Fatal(err)
		}
		page, err := client.ListServiceAccounts(t.Context(), "team", &k0rdent.ListServiceAccountsParams{PageSize: new(2)})
		if err != nil || calls != 2 || len(page.ServiceAccounts) != 1 || page.ServiceAccounts[0].Id != "machine" {
			t.Fatalf("account list after %d requests = %+v, %v", calls, page, err)
		}
	})
}
