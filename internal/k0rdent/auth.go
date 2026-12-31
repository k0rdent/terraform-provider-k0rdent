package k0rdent

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/hardwaremint"
)

// DefaultRefreshSkew is how long before expiry a cached access token is replaced.
const DefaultRefreshSkew = 60 * time.Second

// Credential supplies the grant body for a token mint. Grant runs once per mint
// so an implementation can read a rotated credential.
type Credential interface {
	// Grant is called for each mint so implementations can read rotating credentials.
	Grant() (MintTokenJSONBody, error)
}

type credentialFunc func() (MintTokenJSONBody, error)

// Grant returns the grant body produced by the wrapped function.
func (f credentialFunc) Grant() (MintTokenJSONBody, error) { return f() }

// NewServiceAccountCredential builds a client-credentials grant. A nil narrowing keeps the account's scope and roles.
func NewServiceAccountCredential(clientID, clientSecret string, narrowing *ScopeNarrowing) Credential {
	return credentialFunc(func() (MintTokenJSONBody, error) {
		var body MintTokenJSONBody
		err := body.FromClientCredentialsGrant(ClientCredentialsGrant{
			GrantType:      ClientCredentialsGrantGrantTypeClientCredentials,
			ClientId:       clientID,
			ClientSecret:   clientSecret,
			ScopeNarrowing: narrowing,
		})
		return body, err
	})
}

// NewAPIKeyCredential builds an API key grant. A nil narrowing keeps the key's
// scope and roles.
func NewAPIKeyCredential(apiKey string, narrowing *ScopeNarrowing) Credential {
	return credentialFunc(func() (MintTokenJSONBody, error) {
		var body MintTokenJSONBody
		err := body.FromApiKeyGrant(ApiKeyGrant{
			GrantType:      ApiKeyGrantGrantTypeApiKey,
			ApiKey:         apiKey,
			ScopeNarrowing: narrowing,
		})
		return body, err
	})
}

type tokenCache struct {
	mint  func(ctx context.Context, body MintTokenJSONBody) (*MintTokenResult, error)
	cred  Credential
	skew  time.Duration
	clock func() time.Time

	mu          sync.Mutex
	flight      *tokenFlight
	accessToken string
	refreshAt   time.Time
}

func newTokenCache(cred Credential, skew time.Duration, mint func(context.Context, MintTokenJSONBody) (*MintTokenResult, error)) *tokenCache {
	return &tokenCache{
		mint:  mint,
		cred:  cred,
		skew:  skew,
		clock: time.Now,
	}
}

type tokenFlight struct {
	done chan struct{}
	err  error
}

func (c *tokenCache) get(ctx context.Context) (string, error) {
	for {
		c.mu.Lock()
		if err := ctx.Err(); err != nil {
			c.mu.Unlock()
			return "", err
		}
		if c.accessToken != "" && c.clock().Round(0).Before(c.refreshAt) {
			token := c.accessToken
			c.mu.Unlock()
			return token, nil
		}
		f := c.flight
		if f == nil {
			f = &tokenFlight{done: make(chan struct{})}
			c.flight = f
			c.mu.Unlock()
			return c.runMint(ctx, f)
		}
		c.mu.Unlock()
		if err := f.wait(ctx); err != nil {
			return "", err
		}
		// Recheck freshness after waking. Only one waiter starts a new
		// mint if the token expired or the owner stopped early.
	}
}

func (c *tokenCache) reject(token string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	// A delayed 401 for the old bearer must not evict its replacement.
	if c.accessToken == token {
		c.accessToken = ""
	}
}

func (f *tokenFlight) wait(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-f.done:
		if err := ctx.Err(); err != nil {
			return err
		}
		return f.err
	}
}

func (c *tokenCache) runMint(ctx context.Context, f *tokenFlight) (string, error) {
	defer func() {
		c.mu.Lock()
		c.flight = nil
		close(f.done)
		c.mu.Unlock()
	}()
	mintCtx, stopped := WithDeadlineStop(ctx)
	token, err := c.refresh(mintCtx)
	// This caller's cancellation is private, and so is a mint given up only
	// because this caller's deadline was near. The next waiter mints. A service
	// failure (even a timeout) belongs to everyone waiting on this mint.
	switch {
	case err == nil || errors.Is(err, ctx.Err()):
	case stopped():
		ReportDeadlineStop(ctx)
	default:
		f.err = err
	}
	return token, err
}

func (c *tokenCache) refresh(ctx context.Context) (string, error) {
	body, err := c.cred.Grant()
	if cause := ctx.Err(); cause != nil {
		return "", cause
	}
	if err != nil {
		return "", fmt.Errorf("%w: build token grant: %w", ErrTokenMint, err)
	}
	resp, err := c.mint(ctx, body)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrTokenMint, err)
	}
	if err = resp.CheckAccessToken(); err != nil {
		return "", err
	}
	RegisterDiagnosticSecret(resp.AccessToken)
	lifetime := time.Duration(resp.ExpiresIn) * time.Second
	skew := min(c.skew, lifetime/2)

	c.mu.Lock()
	c.accessToken = resp.AccessToken
	// Wall time includes time the machine spent asleep.
	c.refreshAt = c.clock().Round(0).Add(lifetime - skew)
	c.mu.Unlock()

	return resp.AccessToken, nil
}

type tokenResponseFields TokenResponse

// MintTokenResult is a decoded token answer. It carries the generated response
// fields plus the lifetime in seconds.
type MintTokenResult struct {
	tokenResponseFields

	// ExpiresIn is the lifetime in seconds.
	ExpiresIn int64 `json:"expires_in"`
}

// CheckAccessToken rejects an answer without a usable bearer token or without a
// positive lifetime, reporting ErrTokenMint. A nil receiver fails the same way as
// an empty answer.
func (r *MintTokenResult) CheckAccessToken() error {
	if r == nil {
		return checkAccessToken("", "", 0)
	}
	return checkAccessToken(r.AccessToken, r.TokenType, r.ExpiresIn)
}

// CheckAccessToken applies the same checks to a generated token response, whose
// lifetime is a 32-bit field. A nil receiver fails the same way as an empty answer.
func (r *TokenResponse) CheckAccessToken() error {
	if r == nil {
		return checkAccessToken("", "", 0)
	}
	return checkAccessToken(r.AccessToken, r.TokenType, int64(r.ExpiresIn))
}

func checkAccessToken(token string, tokenType TokenResponseTokenType, lifetime int64) error {
	if token == "" {
		return fmt.Errorf("%w: token endpoint returned no access_token", ErrTokenMint)
	}
	if !validBearerToken(token) {
		return fmt.Errorf("%w: token endpoint returned an invalid access_token", ErrTokenMint)
	}
	if lifetime <= 0 {
		return fmt.Errorf("%w: token endpoint returned expires_in %d, want a positive lifetime in seconds",
			ErrTokenMint, lifetime)
	}
	if lifetime > math.MaxInt64/int64(time.Second) {
		return fmt.Errorf("%w: token endpoint returned an expires_in above the supported duration", ErrTokenMint)
	}
	if !strings.EqualFold(string(tokenType), string(TokenResponseTokenTypeBearer)) {
		return fmt.Errorf("%w: token endpoint returned an unsupported token_type", ErrTokenMint)
	}
	return nil
}

// authTransport adds a bearer only for the configured origin.
type authTransport struct {
	base   http.RoundTripper
	origin *url.URL
	token  func(context.Context) (string, error)
	reject func(string)
}

// RoundTrip adds the bearer token for the configured origin. The mint request and
// any request that already carries an Authorization header pass through untouched.
// A mint failure closes the request body and returns before sending. After a 401
// it drops the bearer and resends a read once with a fresh token. It returns a
// write's 401, because a write is resent only after the caller's ownership check.
func (t *authTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx := req.Context()
	// Preserve caller authorization and leave the mint unauthenticated.
	operation, _ := OperationIDFromContext(ctx)
	if operation == mintTokenOperation || req.Header.Get("Authorization") != "" || !t.ownsHost(req.URL) {
		return t.base.RoundTrip(req)
	}

	resp, err := t.send(req)
	if !t.rejected(resp, err) || !readMethod(req.Method) ||
		(req.Body != nil && req.Body != http.NoBody && req.GetBody == nil) {
		return resp, err
	}

	if resp.Body != nil {
		_ = resp.Body.Close()
	}
	retry := req.Clone(ctx)
	if req.GetBody != nil {
		retry.Body, err = req.GetBody()
		if err != nil {
			return nil, err
		}
	}
	resp, err = t.send(retry)
	t.rejected(resp, err)
	return resp, err
}

// readMethod reports whether a request can be resent after a 401.
func readMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	}
	return false
}

func (t *authTransport) send(req *http.Request) (*http.Response, error) {
	ctx := req.Context()
	tok, err := t.token(ctx)
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}

	clone := req.Clone(ctx)
	clone.Header.Set("Authorization", "Bearer "+tok)
	resp, err := t.base.RoundTrip(clone)
	if resp != nil && resp.Request == nil {
		resp.Request = clone
	}
	return resp, err
}

func (t *authTransport) rejected(resp *http.Response, err error) bool {
	if t.reject == nil || err != nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		return false
	}
	// The provider can refresh the bearer while waiting to resend a deferred request.
	token, _ := strings.CutPrefix(resp.Request.Header.Get("Authorization"), "Bearer ")
	t.reject(token)
	return true
}

func (t *authTransport) ownsHost(u *url.URL) bool {
	return u.Scheme == t.origin.Scheme && strings.EqualFold(u.Host, t.origin.Host)
}

const getClusterKubeconfigOperation = "getClusterKubeconfig"

// NewCredentialTransport limits every wire response and prevents the standard library
// from replaying a credential download.
// Custom transports receive a request that closes its connection and must not replay it themselves.
func NewCredentialTransport(base http.RoundTripper) http.RoundTripper {
	transport := &credentialTransport{base: base}
	if pool, ok := base.(*http.Transport); ok {
		transport.credential = pool.Clone()
		transport.credential.Proxy = SkipProxyForLoopback(pool.Proxy)
		transport.credential.DisableKeepAlives = true
		transport.credential.ForceAttemptHTTP2 = false
		transport.credential.Protocols = new(http.Protocols)
		transport.credential.Protocols.SetHTTP1(true)
	}
	return transport
}

type credentialTransport struct {
	base       http.RoundTripper
	credential *http.Transport
}

// RoundTrip sends a kubeconfig download over a connection pool that cannot be
// reused, and applies the response limit before any provider retry can read it.
func (t *credentialTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	base := t.base
	operation, _ := OperationIDFromContext(req.Context())
	if operation == getClusterKubeconfigOperation {
		if t.credential != nil {
			base = t.credential
		} else {
			req = req.Clone(req.Context())
			req.Close = true
		}
	}
	resp, err := base.RoundTrip(req)
	return limitResponseBody(req, resp), err
}

// CloseIdleConnections closes idle connections in the base pool and, when one
// exists, in the credential pool.
func (t *credentialTransport) CloseIdleConnections() {
	if pool, ok := t.base.(interface{ CloseIdleConnections() }); ok {
		pool.CloseIdleConnections()
	}
	if t.credential != nil {
		t.credential.CloseIdleConnections()
	}
}

// redirectTransport refuses redirects before the HTTP client can expose Location or replay a credential body.
type redirectTransport struct {
	base http.RoundTripper
}

// RoundTrip records the method that reached the transport and turns a redirect
// carrying a Location into a refusal error instead of following it, because
// following would replay the request and its credential.
func (t *redirectTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if tracker, ok := req.Context().Value(requestMethodKey{}).(*requestMethodTracker); ok {
		tracker.method = req.Method
	}
	resp, err := t.base.RoundTrip(req)
	if err != nil || resp == nil {
		return resp, err
	}
	switch resp.StatusCode {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther,
		http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		if location := resp.Header.Get("Location"); location != "" {
			if resp.Body != nil {
				_ = resp.Body.Close()
			}
			return nil, refusedRedirect(req, resp, location)
		}
	}
	return limitResponseBody(req, resp), nil
}

// CloseIdleConnections closes idle connections on the wrapped transport.
func (t *redirectTransport) CloseIdleConnections() {
	if pool, ok := t.base.(interface{ CloseIdleConnections() }); ok {
		pool.CloseIdleConnections()
	}
}

func refusedRedirect(req *http.Request, resp *http.Response, location string) error {
	operation, _ := OperationIDFromContext(req.Context())
	destination := "an invalid destination"
	if target, err := req.URL.Parse(location); err == nil && target.Host != "" {
		origin := url.URL{Scheme: target.Scheme, Host: target.Host}
		destination = fmt.Sprintf("%q", origin.String())
	}
	cause := fmt.Errorf("k0rdent: refusing to follow %q from %s %s to %s: "+
		"a redirect replays the request, credential included. "+
		"Point the endpoint at the address the API is served on",
		resp.Status, req.Method, req.URL.EscapedPath(), destination)
	var message string
	if operation == mintTokenOperation {
		message = cause.Error()
	}
	failure := NewAPIErrorWithMessage(resp, nil, operation, message)
	failure.Header = failure.Header.Clone()
	failure.Header.Del("Location")
	failure.cause = cause
	return failure
}

func validBearerToken(token string) bool {
	return token != "" && !strings.ContainsFunc(token, func(r rune) bool { return r <= ' ' || r > '~' })
}

type hardwareMintTransport struct {
	base       http.RoundTripper
	file, host string
}

// PaceHardwareMints paces token requests to the release API. Requests to local recorders
// are paced when the recorder forwards them, so each mint takes one turn.
func PaceHardwareMints(base http.RoundTripper, get func(string) string) http.RoundTripper {
	file, host := get(hardwaremint.FileEnv), get(hardwaremint.HostEnv)
	if file == "" || host == "" {
		return base
	}
	if prior, ok := base.(hardwareMintTransport); ok && prior.file == file && strings.EqualFold(prior.host, host) {
		return base
	}
	if base == nil {
		base = ownPool()
	}
	return hardwareMintTransport{base: base, file: file, host: host}
}

// RoundTrip waits for a mint turn before forwarding token requests to the release API.
func (t hardwareMintTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodPost && strings.EqualFold(req.URL.Host, t.host) &&
		strings.HasSuffix(req.URL.Path, "/v1/regions/global/auth/token") {
		if err := hardwaremint.Wait(req.Context(), t.file); err != nil {
			if req.Body != nil {
				_ = req.Body.Close()
			}
			return nil, err
		}
	}
	return t.base.RoundTrip(req)
}

// CloseIdleConnections lets the client close its underlying connection pools.
func (t hardwareMintTransport) CloseIdleConnections() {
	if closer, ok := t.base.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}
