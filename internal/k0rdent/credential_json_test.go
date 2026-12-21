package k0rdent

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestCredentialRequestWireJSON(t *testing.T) {
	const server = "https://example.test"
	value := "fixture<>&\""
	scope := &ScopeNarrowing{}
	events := []string{}
	overlap := false
	for _, tc := range []struct {
		name    string
		request func() (*http.Request, error)
		want    string
	}{
		{"api key from", mintRequest(func(body *MintTokenJSONBody) error {
			return body.FromApiKeyGrant(ApiKeyGrant{ApiKey: value, GrantType: "api_key", ScopeNarrowing: scope})
		}), `{"api_key":"fixture\u003c\u003e\u0026\"","grant_type":"api_key","scope_narrowing":{}}`},
		{"api key merge", mintRequest(func(body *MintTokenJSONBody) error {
			return body.MergeApiKeyGrant(ApiKeyGrant{ApiKey: value, GrantType: "api_key"})
		}), `{"api_key":"fixture\u003c\u003e\u0026\"","grant_type":"api_key"}`},
		{"client credentials from", mintRequest(func(body *MintTokenJSONBody) error {
			return body.FromClientCredentialsGrant(ClientCredentialsGrant{ClientId: "client", ClientSecret: value, GrantType: "client_credentials"})
		}), `{"client_id":"client","client_secret":"fixture\u003c\u003e\u0026\"","grant_type":"client_credentials"}`},
		{"client credentials merge", mintRequest(func(body *MintTokenJSONBody) error {
			return body.MergeClientCredentialsGrant(ClientCredentialsGrant{ClientId: "client", ClientSecret: value, GrantType: "client_credentials", ScopeNarrowing: scope})
		}), `{"client_id":"client","client_secret":"fixture\u003c\u003e\u0026\"","grant_type":"client_credentials","scope_narrowing":{}}`},
		{"refresh from", mintRequest(func(body *MintTokenJSONBody) error {
			return body.FromRefreshTokenGrant(RefreshTokenGrant{GrantType: "refresh_token", RefreshToken: &value, ScopeNarrowing: scope})
		}), `{"grant_type":"refresh_token","refresh_token":"fixture\u003c\u003e\u0026\"","scope_narrowing":{}}`},
		{"refresh merge", mintRequest(func(body *MintTokenJSONBody) error {
			if err := body.FromRefreshTokenGrant(RefreshTokenGrant{GrantType: "refresh_token", ScopeNarrowing: scope}); err != nil {
				return err
			}
			return body.MergeRefreshTokenGrant(RefreshTokenGrant{GrantType: "refresh_token", RefreshToken: &value})
		}), `{"grant_type":"refresh_token","refresh_token":"fixture\u003c\u003e\u0026\"","scope_narrowing":{}}`},
		{"refresh without token", mintRequest(func(body *MintTokenJSONBody) error {
			return body.FromRefreshTokenGrant(RefreshTokenGrant{GrantType: "refresh_token"})
		}), `{"grant_type":"refresh_token"}`},
		{"webhook create", func() (*http.Request, error) {
			return NewCreateWebhookSubscriptionRequest(server, CreateWebhookSubscriptionJSONRequestBody{EventTypes: &events, Secret: &value, Url: "https://example.test/hook"})
		}, `{"event_types":[],"secret":"fixture\u003c\u003e\u0026\"","url":"https://example.test/hook"}`},
		{"webhook create without secret", func() (*http.Request, error) {
			return NewCreateWebhookSubscriptionRequest(server, CreateWebhookSubscriptionJSONRequestBody{Url: "https://example.test/hook"})
		}, `{"url":"https://example.test/hook"}`},
		{"webhook rotation", func() (*http.Request, error) {
			return NewRotateWebhookSubscriptionSecretRequest(server, uuid.Nil, RotateWebhookSubscriptionSecretJSONRequestBody{Overlap: &overlap, Secret: &value})
		}, `{"overlap":false,"secret":"fixture\u003c\u003e\u0026\""}`},
		{"webhook rotation without secret", func() (*http.Request, error) {
			return NewRotateWebhookSubscriptionSecretRequest(server, uuid.Nil, RotateWebhookSubscriptionSecretJSONRequestBody{})
		}, `{}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := tc.request()
			if err != nil {
				t.Fatal(err)
			}
			defer req.Body.Close()
			got, err := io.ReadAll(req.Body)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tc.want {
				t.Errorf("request body = %s, want %s", got, tc.want)
			}
		})
	}
}

func mintRequest(setGrant func(*MintTokenJSONBody) error) func() (*http.Request, error) {
	return func() (*http.Request, error) {
		var body MintTokenJSONBody
		if err := setGrant(&body); err != nil {
			return nil, err
		}
		return NewMintTokenRequest("https://example.test", body)
	}
}

func TestCredentialRequestFormatting(t *testing.T) {
	value := "wire-only-fixture"
	grant := ApiKeyGrant{ApiKey: value}
	var mint MintTokenJSONBody
	if err := mint.FromApiKeyGrant(grant); err != nil {
		t.Fatal(err)
	}
	for _, body := range []any{
		grant, &grant, mint, &mint,
		ClientCredentialsGrant{ClientSecret: value},
		RefreshTokenGrant{RefreshToken: &value},
		CreateWebhookSubscriptionJSONRequestBody{Secret: &value},
		RotateWebhookSubscriptionSecretJSONRequestBody{Secret: &value},
		MintTokenFormdataBody{ClientSecret: &value},
		MintTokenFormdataRequestBody{ClientSecret: &value, RefreshToken: &value},
	} {
		for _, format := range []string{"%s", "%v", "%+v", "%#v"} {
			if got := fmt.Sprintf(format, body); !strings.Contains(got, "[REDACTED]") || strings.Contains(got, value) {
				t.Errorf("%T with %s did not redact the request", body, format)
			}
		}
	}
}
