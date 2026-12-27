package sdk

import (
	"context"
	"errors"
	"net/http"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

// TokenGrant holds a JSON grant constructed for MintToken. The zero value has no grant and is refused before a request is sent.
type TokenGrant struct {
	body *k0rdent.MintTokenJSONBody
}

// TokenResponse contains a minted access token and its lifetime metadata.
type TokenResponse = k0rdent.MintTokenResult

// MintToken exchanges a JSON grant for an access token and validates the token response.
func (c *Client) MintToken(ctx context.Context, grant TokenGrant, editors ...k0rdent.RequestEditorFn) (TokenResponse, error) {
	return c.mintToken(ctx, func(attempt context.Context) (*http.Response, error) {
		if grant.body == nil {
			return nil, errors.New("select a JSON token grant before minting")
		}
		return c.wire.MintToken(attempt, *grant.body, editors...)
	})
}

// MintTokenWithFormData exchanges a form-encoded grant for an access token and validates the token response.
func (c *Client) MintTokenWithFormData(ctx context.Context, grant k0rdent.MintTokenFormdataRequestBody, editors ...k0rdent.RequestEditorFn) (TokenResponse, error) {
	return c.mintToken(ctx, func(attempt context.Context) (*http.Response, error) {
		return c.wire.MintTokenWithFormdataBody(attempt, grant, editors...)
	})
}

func (c *Client) mintToken(ctx context.Context, send func(context.Context) (*http.Response, error)) (TokenResponse, error) {
	const operation = "mintToken"
	response, err := behavior.Send(ctx, c.policy, http.MethodPost, operation, send)
	if err != nil {
		return TokenResponse{}, err
	}
	token, err := k0rdent.DecodeMintResponse(response.HTTP, response.Body)
	if err != nil {
		return TokenResponse{}, err
	}
	return *token, nil
}

// NewAPIKeyGrant builds a JSON grant for an API key. A nil scope keeps the key's existing scope.
func NewAPIKeyGrant(key string, scope *k0rdent.ScopeNarrowing) (TokenGrant, error) {
	var body k0rdent.MintTokenJSONBody
	if err := body.FromApiKeyGrant(k0rdent.ApiKeyGrant{ApiKey: key, ScopeNarrowing: scope}); err != nil {
		return TokenGrant{}, err
	}
	return TokenGrant{body: &body}, nil
}

// NewClientCredentialsGrant builds a JSON grant for a service account. A nil scope keeps the account's existing scope.
func NewClientCredentialsGrant(id, secret string, scope *k0rdent.ScopeNarrowing) (TokenGrant, error) {
	var body k0rdent.MintTokenJSONBody
	if err := body.FromClientCredentialsGrant(k0rdent.ClientCredentialsGrant{
		ClientId: id, ClientSecret: secret, ScopeNarrowing: scope,
	}); err != nil {
		return TokenGrant{}, err
	}
	return TokenGrant{body: &body}, nil
}

// NewRefreshTokenGrant selects a refresh token for MintToken. A nil token
// lets the browser supply the refresh cookie.
func NewRefreshTokenGrant(token *string, scope *k0rdent.ScopeNarrowing) (TokenGrant, error) {
	var body k0rdent.MintTokenJSONBody
	if err := body.FromRefreshTokenGrant(k0rdent.RefreshTokenGrant{RefreshToken: token, ScopeNarrowing: scope}); err != nil {
		return TokenGrant{}, err
	}
	return TokenGrant{body: &body}, nil
}
