package k0rdent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// fakeAPI stands in for the gateway: it mints tokens and serves one read.
type fakeAPI struct {
	mints       atomic.Int64
	reads       atomic.Int64
	mintBody    atomic.Value // last mint body, as map[string]any
	authSeen    atomic.Value // last Authorization header on a read
	lifetime    int          // expires_in to report
	mintRelease <-chan struct{}
	readSays    int // status for the read; 0 means 200
	readStatus  func(string) int
}

func (f *fakeAPI) server(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/regions/global/auth/token", func(w http.ResponseWriter, r *http.Request) {
		n := f.mints.Add(1)
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		body["_contentType"] = r.Header.Get("Content-Type")
		body["_authorization"] = r.Header.Get("Authorization")
		f.mintBody.Store(body)
		if f.mintRelease != nil {
			select {
			case <-f.mintRelease:
			case <-r.Context().Done():
				return
			}
		}
		lifetime := f.lifetime
		if lifetime == 0 {
			lifetime = 900
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "token-" + string(rune('0'+n)),
			"token_type":   "Bearer",
			"expires_in":   lifetime,
		})
	})
	mux.HandleFunc("GET /v1/regions/{region}/compute/cluster-types", func(w http.ResponseWriter, r *http.Request) {
		f.reads.Add(1)
		f.authSeen.Store(r.Header.Get("Authorization"))
		status := f.readSays
		if f.readStatus != nil {
			status = f.readStatus(r.Header.Get("Authorization"))
		}
		if status != 0 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{"code": status, "message": "denied"},
			})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"clusterTypes": []any{}})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func testClient(t *testing.T, srv *httptest.Server, opts ...Option) *ClientWithResponses {
	t.Helper()
	all := append([]Option{
		WithCredential(NewServiceAccountCredential("sa-tf@vendor.iam", "k0r_secret", nil)),
	}, opts...)
	c, err := New(srv.URL, all...)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return c
}

// The mint is a JSON body with a grant_type discriminator, not RFC 6749
// form-encoded client credentials. Getting this wrong is the obvious reflex and
// produces a 400 that reads like a bad secret.
func TestMint_IsJSONWithGrantTypeDiscriminator(t *testing.T) {
	f := &fakeAPI{}
	srv := f.server(t)
	c := testClient(t, srv)

	if _, err := c.ListClusterTypesWithResponse(context.Background(), "us-texas-1", nil); err != nil {
		t.Fatalf("read: %v", err)
	}

	body, _ := f.mintBody.Load().(map[string]any)
	if body == nil {
		t.Fatal("no mint request was made")
	}
	if ct, _ := body["_contentType"].(string); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("mint Content-Type = %q, want application/json", ct)
	}
	if got := body["grant_type"]; got != "client_credentials" {
		t.Errorf("grant_type = %v, want client_credentials", got)
	}
	if got := body["client_id"]; got != "sa-tf@vendor.iam" {
		t.Errorf("client_id = %v", got)
	}
	if got := body["client_secret"]; got != "k0r_secret" {
		t.Errorf("client_secret = %v", got)
	}
	// The token endpoint is anonymous; sending a bearer to it is at best noise.
	if got, _ := body["_authorization"].(string); got != "" {
		t.Errorf("mint carried Authorization %q, want none", got)
	}
	if got, _ := f.authSeen.Load().(string); got != "Bearer token-1" {
		t.Errorf("read Authorization = %q, want the minted token", got)
	}
}

// The typed MintToken sends the grant. MintTokenJSONRequestBody used to be a
// defined type over the union, which drops the union's MarshalJSON, so the
// request went out as `{}` and the server answered 400.
func TestMintToken_TypedCallSendsTheGrant(t *testing.T) {
	f := &fakeAPI{}
	srv := f.server(t)
	c, err := New(srv.URL)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	var grant MintTokenJSONBody
	if err := grant.FromClientCredentialsGrant(ClientCredentialsGrant{
		GrantType:    ClientCredentialsGrantGrantTypeClientCredentials,
		ClientId:     "id",
		ClientSecret: "secret",
	}); err != nil {
		t.Fatalf("FromClientCredentialsGrant: %v", err)
	}

	resp, err := c.MintTokenWithResponse(context.Background(), MintTokenJSONRequestBody(grant))
	if err != nil {
		t.Fatalf("MintTokenWithResponse: %v", err)
	}
	if resp.JSON200 == nil {
		t.Fatalf("mint answered %s with no token", resp.Status())
	}
	sent, _ := f.mintBody.Load().(map[string]any)
	if sent["grant_type"] != "client_credentials" || sent["client_id"] != "id" || sent["client_secret"] != "secret" {
		t.Errorf("the mint received %v, want the client_credentials grant", sent)
	}
}

func TestMint_APIKeyGrantShape(t *testing.T) {
	f := &fakeAPI{}
	srv := f.server(t)
	c, err := New(srv.URL, WithCredential(NewAPIKeyCredential("k0r_abc", nil)))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := c.ListClusterTypesWithResponse(context.Background(), "us-texas-1", nil); err != nil {
		t.Fatalf("read: %v", err)
	}
	body, _ := f.mintBody.Load().(map[string]any)
	if got := body["grant_type"]; got != "api_key" {
		t.Errorf("grant_type = %v, want api_key", got)
	}
	if got := body["api_key"]; got != "k0r_abc" {
		t.Errorf("api_key = %v", got)
	}
}

// The reason the cache exists. The auth service allows 10 mints per 60s per
// credential and Terraform's default parallelism is 10, so ten concurrent
// operations must cost one mint, not ten.
func TestTokenCache_ConcurrentCallersMintOnce(t *testing.T) {
	const parallelism = 10 // Terraform's default
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	mintRelease := make(chan struct{})
	ready := make(chan struct{}, parallelism)
	f := &fakeAPI{mintRelease: mintRelease}
	srv := f.server(t)
	c := testClient(t, srv, WithClientOption(WithRequestEditorFn(func(_ context.Context, req *http.Request) error {
		if req.Method == http.MethodGet {
			ready <- struct{}{}
		}
		return nil
	})))

	var wg sync.WaitGroup
	errs := make(chan error, parallelism)
	for range parallelism {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := c.ListClusterTypesWithResponse(ctx, "us-texas-1", nil); err != nil {
				errs <- err
			}
		}()
	}
	for range parallelism {
		select {
		case <-ready:
		case <-ctx.Done():
			t.Fatal("the concurrent reads did not all reach the client")
		}
	}
	close(mintRelease)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("read: %v", err)
	}

	if got := f.mints.Load(); got != 1 {
		t.Errorf("mints = %d, want 1 for %d concurrent calls", got, parallelism)
	}
	if got := f.reads.Load(); got != parallelism {
		t.Errorf("reads = %d, want %d", got, parallelism)
	}
}

func TestTokenCache_ReusesTokenAcrossSequentialCalls(t *testing.T) {
	f := &fakeAPI{}
	srv := f.server(t)
	c := testClient(t, srv)
	for range 5 {
		if _, err := c.ListClusterTypesWithResponse(context.Background(), "us-texas-1", nil); err != nil {
			t.Fatalf("read: %v", err)
		}
	}
	if got := f.mints.Load(); got != 1 {
		t.Errorf("mints = %d, want 1", got)
	}
}

func TestMintTokenResult_CheckAccessTokenAcceptsBearerCaseInsensitively(t *testing.T) {
	for _, tt := range []struct {
		tokenType TokenResponseTokenType
		wantErr   bool
	}{
		{tokenType: "Bearer"},
		{tokenType: "bearer"},
		{tokenType: "BEARER"},
		{tokenType: "mac", wantErr: true},
	} {
		t.Run(string(tt.tokenType), func(t *testing.T) {
			token := mintedTokenFixture(900)
			token.TokenType = tt.tokenType
			err := token.CheckAccessToken()
			if (err != nil) != tt.wantErr {
				t.Fatalf("CheckAccessToken() error = %v, wantErr %t", err, tt.wantErr)
			}
		})
	}
}

func mintedTokenFixture(lifetime int64) *MintTokenResult {
	return &MintTokenResult{
		tokenResponseFields: tokenResponseFields{AccessToken: "tok", TokenType: TokenResponseTokenTypeBearer},
		ExpiresIn:           lifetime,
	}
}

// A cluster create outlives the 900-second token and there is no refresh token,
// so the credential has to be re-presented mid-run.
func TestTokenCache_RefreshesBeforeExpiry(t *testing.T) {
	cred := NewServiceAccountCredential("id", "secret", nil)
	var mints int
	now := time.Now()
	cache := newTokenCache(cred, DefaultRefreshSkew, func(context.Context, MintTokenJSONBody) (*MintTokenResult, error) {
		mints++
		return mintedTokenFixture(900), nil
	})
	cache.clock = func() time.Time { return now }

	if _, err := cache.get(context.Background()); err != nil {
		t.Fatalf("first get: %v", err)
	}
	if mints != 1 {
		t.Fatalf("mints = %d after first get, want 1", mints)
	}

	// Well inside the window: no new mint.
	now = now.Add(600 * time.Second)
	if _, err := cache.get(context.Background()); err != nil {
		t.Fatalf("get inside window: %v", err)
	}
	if mints != 1 {
		t.Errorf("mints = %d at t+600s, want 1", mints)
	}

	// Inside the skew: mint again rather than send a token about to die.
	now = now.Add(argMax(900-600, 0) * time.Second).Add(-30 * time.Second)
	if _, err := cache.get(context.Background()); err != nil {
		t.Fatalf("get inside skew: %v", err)
	}
	if mints != 2 {
		t.Errorf("mints = %d at 30s before expiry, want 2", mints)
	}
}

func argMax(a, b int) time.Duration {
	if a > b {
		return time.Duration(a)
	}
	return time.Duration(b)
}

// expires_in is read from the response, not assumed to be 900: it is stamped on
// the identity-provider client at registration and an operator can change it.
func TestTokenCache_HonoursShortExpiresIn(t *testing.T) {
	var mints int
	now := time.Now()
	cache := newTokenCache(
		NewServiceAccountCredential("id", "secret", nil),
		10*time.Second,
		func(context.Context, MintTokenJSONBody) (*MintTokenResult, error) {
			mints++
			return mintedTokenFixture(30), nil
		})
	cache.clock = func() time.Time { return now }

	if _, err := cache.get(context.Background()); err != nil {
		t.Fatal(err)
	}
	now = now.Add(25 * time.Second) // inside a 10s skew on a 30s token
	if _, err := cache.get(context.Background()); err != nil {
		t.Fatal(err)
	}
	if mints != 2 {
		t.Errorf("mints = %d, want 2 -- a 30s token must not be cached for 900s", mints)
	}
}

// A token that lives no longer than the skew would otherwise be stale the moment
// it is cached, so every request would mint and the 10-per-minute budget would
// run out on the eleventh. The skew shrinks to half the lifetime instead.
func TestTokenCache_TokenShorterThanSkewIsStillCached(t *testing.T) {
	f := &fakeAPI{lifetime: 30}
	srv := f.server(t)
	c := testClient(t, srv) // DefaultRefreshSkew, 60s
	for range 5 {
		if _, err := c.ListClusterTypesWithResponse(context.Background(), "us-texas-1", nil); err != nil {
			t.Fatalf("read: %v", err)
		}
	}
	if got := f.mints.Load(); got != 1 {
		t.Errorf("mints = %d for 5 calls on a 30s token, want 1", got)
	}
}

func TestTokenCache_ClampsSkewToHalfTheLifetime(t *testing.T) {
	var mints int
	now := time.Now()
	cache := newTokenCache(
		NewServiceAccountCredential("id", "secret", nil),
		DefaultRefreshSkew,
		func(context.Context, MintTokenJSONBody) (*MintTokenResult, error) {
			mints++
			return mintedTokenFixture(30), nil
		})
	cache.clock = func() time.Time { return now }

	start := now
	for _, step := range []struct {
		at    time.Duration
		mints int
	}{
		{0, 1},
		{14 * time.Second, 1}, // still in the first half of a 30s token
		{15 * time.Second, 2}, // half the lifetime left: replace it
	} {
		now = start.Add(step.at)
		if _, err := cache.get(context.Background()); err != nil {
			t.Fatalf("get at t+%s: %v", step.at, err)
		}
		if mints != step.mints {
			t.Errorf("mints = %d at t+%s, want %d", mints, step.at, step.mints)
		}
	}
}

// expires_in is required and is the token's lifetime in seconds. Zero or less
// means a token that is already dead, or a field the server left out and JSON
// decoded to 0. Caching it would mint on every request, so say so instead.
func TestTokenCache_RefusesANonPositiveExpiresIn(t *testing.T) {
	for _, expiresIn := range []int64{0, -1} {
		cache := newTokenCache(
			NewServiceAccountCredential("id", "secret", nil),
			DefaultRefreshSkew,
			func(context.Context, MintTokenJSONBody) (*MintTokenResult, error) {
				return mintedTokenFixture(expiresIn), nil
			})
		tok, err := cache.get(context.Background())
		if !errors.Is(err, ErrTokenMint) || !strings.Contains(err.Error(), "expires_in") {
			t.Errorf("expires_in %d: get = %q, %v, want an ErrTokenMint naming expires_in", expiresIn, tok, err)
		}
	}
}

func TestTokenCache_DoesNotMintAfterGrantCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	credential := NewServiceAccountCredential("id", "secret", nil)
	grant := credentialFunc(func() (MintTokenJSONBody, error) {
		cancel()
		return credential.Grant()
	})
	var mints int
	cache := newTokenCache(grant, DefaultRefreshSkew,
		func(context.Context, MintTokenJSONBody) (*MintTokenResult, error) {
			mints++
			return mintedTokenFixture(900), nil
		})
	token, err := cache.get(ctx)
	if token != "" || err != context.Canceled || mints != 0 {
		t.Fatalf("canceled get returned token present=%t, error=%v, mints=%d", token != "", err, mints)
	}

	token, err = cache.get(t.Context())
	if token != "tok" || err != nil || mints != 1 {
		t.Fatalf("next get returned error %v after %d mints", err, mints)
	}
}

func TestAuthTransportRefreshesOneTokenForConcurrent401s(t *testing.T) {
	const callers = 4
	var rejected atomic.Int64
	allStale := make(chan struct{})
	f := &fakeAPI{readStatus: func(bearer string) int {
		if bearer != "Bearer token-1" {
			return 0
		}
		if rejected.Add(1) == callers {
			close(allStale)
		}
		<-allStale
		return http.StatusUnauthorized
	}}
	c := testClient(t, f.server(t))
	var pending sync.WaitGroup
	for range callers {
		pending.Go(func() {
			r, err := c.ListClusterTypesWithResponse(t.Context(), "us-texas-1", nil)
			if err == nil {
				err = CheckResponse(r.HTTPResponse, r.Body)
			}
			if err != nil {
				t.Errorf("read with refreshed token: %v", err)
			}
		})
	}
	pending.Wait()
	if mints, reads := f.mints.Load(), f.reads.Load(); mints != 2 || reads != 2*callers {
		t.Errorf("mints = %d, reads = %d, want 2 mints and %d reads", mints, reads, 2*callers)
	}
}

func TestAuthTransportReturnsTheSecond401(t *testing.T) {
	f := &fakeAPI{readSays: http.StatusUnauthorized}
	c := testClient(t, f.server(t))
	r, err := c.ListClusterTypesWithResponse(t.Context(), "us-texas-1", nil)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	var refused *APIError
	if err := CheckResponse(r.HTTPResponse, r.Body); !errors.As(err, &refused) ||
		refused.StatusCode != http.StatusUnauthorized || refused.Message != "denied" {
		t.Errorf("CheckResponse = %v, want the platform's 401 diagnostic", err)
	}
	if mints, reads := f.mints.Load(), f.reads.Load(); mints != 2 || reads != 2 {
		t.Errorf("mints = %d, reads = %d, want one retry after the first 401", mints, reads)
	}
}

// The second token was refused too, so the next operation has to mint another.
func TestAuthTransportDropsTheTokenOfTheSecond401(t *testing.T) {
	f := &fakeAPI{readStatus: func(bearer string) int {
		if bearer == "Bearer token-1" || bearer == "Bearer token-2" {
			return http.StatusUnauthorized
		}
		return http.StatusOK
	}}
	c := testClient(t, f.server(t))
	for i, want := range []int{http.StatusUnauthorized, http.StatusOK} {
		r, err := c.ListClusterTypesWithResponse(t.Context(), "us-texas-1", nil)
		if err != nil {
			t.Fatal(err)
		}
		if r.StatusCode() != want {
			t.Errorf("read %d answered %d, want %d", i+1, r.StatusCode(), want)
		}
	}
	if mints, reads := f.mints.Load(), f.reads.Load(); mints != 3 || reads != 3 {
		t.Errorf("mints = %d, reads = %d, want 3 of each", mints, reads)
	}
}

// TestTokenCacheKeepsItsTokenAfterALate401 checks that a late 401 from a slow
// request doesn't invalidate a token another request has already renewed.
func TestTokenCacheKeepsItsTokenAfterALate401(t *testing.T) {
	mints := 0
	cache := newTokenCache(NewAPIKeyCredential("key", nil), DefaultRefreshSkew, func(context.Context, MintTokenJSONBody) (*MintTokenResult, error) {
		mints++
		minted := mintedTokenFixture(900)
		minted.AccessToken = "token-" + strconv.Itoa(mints)
		return minted, nil
	})
	get := func(want string) {
		t.Helper()
		if token, err := cache.get(t.Context()); err != nil || token != want {
			t.Fatalf("token = %q, %v, want %q", token, err, want)
		}
	}
	get("token-1")
	cache.reject("token-1")
	get("token-2")
	cache.reject("token-1")
	get("token-2")
}

func TestAuthTransport_MintFailureSurfaces(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/regions/global/auth/token", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error": map[string]any{"code": 429, "message": "rate limit exceeded", "requestId": "req-429"},
		})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c, err := New(srv.URL, WithCredential(NewServiceAccountCredential("id", "secret", nil)))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	_, err = c.ListClusterTypesWithResponse(context.Background(), "us-texas-1", nil)
	if err == nil {
		t.Fatal("read succeeded despite a failing mint")
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("error %v (%T) does not unwrap to *APIError", err, err)
	}
	if apiErr.StatusCode != http.StatusTooManyRequests || apiErr.RequestID != "req-429" {
		t.Errorf("got %+v, want the 429 and its requestId", apiErr)
	}
}

// A refused mint and a refused operation can carry the same 401. Only the
// first says the credential itself is bad, so a caller has to be able to
// tell them apart without parsing text.
func TestAuthTransport_MintFailureIsErrTokenMint(t *testing.T) {
	mintAnswers := func(status int, body map[string]any) *httptest.Server {
		mux := http.NewServeMux()
		mux.HandleFunc("POST /v1/regions/global/auth/token", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(body)
		})
		srv := httptest.NewServer(mux)
		t.Cleanup(srv.Close)
		return srv
	}
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()

	unbuildable := credentialFunc(func() (MintTokenJSONBody, error) {
		return MintTokenJSONBody{}, errors.New("key file unreadable")
	})

	tests := []mintFailureCase{
		{"the mint is refused", mintAnswers(http.StatusUnauthorized, map[string]any{
			"error": map[string]any{"code": 401, "message": "invalid client credentials"},
		}), nil, http.StatusUnauthorized, "mint access token: "},
		{"the mint answers without a token", mintAnswers(http.StatusOK, map[string]any{
			"token_type": "Bearer", "expires_in": 900,
		}), nil, 0, "no access_token"},
		{"the mint never reaches the server", gone, nil, 0, "mint access token: "},
		{"the grant can't be built", mintAnswers(http.StatusOK, map[string]any{}), unbuildable, 0,
			"build token grant: key file unreadable"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			checkMintFailure(t, tc)
		})
	}

	// The operation's own 401, after a good mint, is not a mint failure.
	f := &fakeAPI{readSays: http.StatusUnauthorized}
	r, err := testClient(t, f.server(t)).ListClusterTypesWithResponse(context.Background(), "us-texas-1", nil)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if err := CheckResponse(r.HTTPResponse, r.Body); err == nil || errors.Is(err, ErrTokenMint) {
		t.Errorf("CheckResponse = %v, want a 401 that is not ErrTokenMint", err)
	}
}

func TestAuthTransportClosesTheUnsentBodyWhenTheMintFails(t *testing.T) {
	body := &requestBody{Reader: strings.NewReader(`{"example":"value"}`)}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://example.test/resource", body)
	if err != nil {
		t.Fatal(err)
	}
	transport := &authTransport{
		origin: req.URL,
		token:  func(context.Context) (string, error) { return "", ErrTokenMint },
	}
	reply, err := transport.RoundTrip(req)
	if reply != nil || !errors.Is(err, ErrTokenMint) || !body.closed {
		t.Fatalf("failed mint left the body open: closed = %v, response = %v, error = %v", body.closed, reply, err)
	}
}

// A write answered 401 goes back to the caller so a resend passes its checks.
// The rejected bearer is still dropped for the next request.
func TestAuthTransportReturnsAWrites401WithoutResending(t *testing.T) {
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		t.Run(method, func(t *testing.T) {
			var sends int
			var dropped []string
			transport := &authTransport{
				base: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					sends++
					return &http.Response{StatusCode: http.StatusUnauthorized, Body: http.NoBody, Request: req}, nil
				}),
				origin: &url.URL{Scheme: "https", Host: "example.test"},
				token:  func(context.Context) (string, error) { return "stale", nil },
				reject: func(token string) { dropped = append(dropped, token) },
			}
			req, err := http.NewRequestWithContext(t.Context(), method, "https://example.test/resource",
				strings.NewReader(`{"example":"value"}`))
			if err != nil {
				t.Fatal(err)
			}
			resp, err := transport.RoundTrip(req)
			if err != nil || resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("RoundTrip = %v, %v, want the 401", resp, err)
			}
			if sends != 1 || !slices.Equal(dropped, []string{"stale"}) {
				t.Errorf("sends = %d, dropped = %q, want one send and the stale bearer dropped", sends, dropped)
			}
		})
	}
}

func TestTokenCacheRefreshesAfterWallClockJump(t *testing.T) {
	now := time.Now()
	mints := 0
	cache := newTokenCache(NewAPIKeyCredential("test-key", nil), 0,
		func(context.Context, MintTokenJSONBody) (*MintTokenResult, error) {
			mints++
			return &MintTokenResult{
				tokenResponseFields: tokenResponseFields{AccessToken: "test-token", TokenType: TokenResponseTokenTypeBearer},
				ExpiresIn:           60,
			}, nil
		})
	cache.clock = func() time.Time { return now }
	if _, err := cache.get(t.Context()); err != nil {
		t.Fatal(err)
	}
	if deadline := now.Round(0).Add(time.Minute); cache.refreshAt != deadline {
		t.Error("refresh deadline must contain only wall time")
	}
	now = now.Round(0).Add(2 * time.Minute)
	if _, err := cache.get(t.Context()); err != nil {
		t.Fatal(err)
	}
	if mints != 2 {
		t.Errorf("mints = %d, want 2 after the wall clock jumped", mints)
	}
}

// A gateway's 401 means the write never reached the service, and it's still
// returned: the object may have changed since the caller checked it.
func TestAuthTransportWrite401Envelopes(t *testing.T) {
	for name, body := range map[string]string{
		"gateway": `{"code":"UNAUTHENTICATED","message":"bearer rejected"}`,
		"service": `{"error":{"code":401,"message":"access refused"}}`,
	} {
		for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
			t.Run(name+"/"+method, func(t *testing.T) { checkWrite401IsReturned(t, method, body) })
		}
	}
}

func checkWrite401IsReturned(t *testing.T, method, body string) {
	t.Helper()
	sends, rejections := 0, 0
	req, err := http.NewRequestWithContext(t.Context(), method, "https://example.test/resource", strings.NewReader(`{"example":"value"}`))
	if err != nil {
		t.Fatal(err)
	}
	transport := &authTransport{
		origin: req.URL,
		token:  func(context.Context) (string, error) { return "stale", nil },
		reject: func(string) { rejections++ },
		base: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			sends++
			return &http.Response{StatusCode: http.StatusUnauthorized, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
		}),
	}
	resp, err := transport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if sends != 1 || rejections != 1 || resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("sends = %d, rejections = %d, status = %d, want one of each and the 401", sends, rejections, resp.StatusCode)
	}
	if raw, err := io.ReadAll(resp.Body); err != nil || string(raw) != body {
		t.Errorf("returned 401 body = %q, %v, want %q", raw, err, body)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

type requestBody struct {
	*strings.Reader
	closed bool
}

func (b *requestBody) Close() error {
	b.closed = true
	return nil
}

type mintFailureCase struct {
	name      string
	srv       *httptest.Server
	cred      Credential
	wantAPI   int
	wantInMsg string
}

func checkMintFailure(t *testing.T, tc mintFailureCase) {
	t.Helper()
	cred := tc.cred
	if cred == nil {
		cred = NewServiceAccountCredential("id", "secret", nil)
	}
	c, err := New(tc.srv.URL, WithCredential(cred))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	_, err = c.ListClusterTypesWithResponse(context.Background(), "us-texas-1", nil)
	if !errors.Is(err, ErrTokenMint) {
		t.Fatalf("error %v is not ErrTokenMint", err)
	}
	if !strings.Contains(err.Error(), tc.wantInMsg) {
		t.Errorf("error %q, want it to contain %q", err, tc.wantInMsg)
	}
	var apiErr *APIError
	if tc.wantAPI != 0 && (!errors.As(err, &apiErr) || apiErr.StatusCode != tc.wantAPI) {
		t.Errorf("error %v, want it to still unwrap to the %d *APIError", err, tc.wantAPI)
	}
}

func TestRedactDiagnosticMintedTokenRegistration(t *testing.T) {
	freshDiagnosticSecrets(t)
	const token = "minted-sdk-token-abcdefghijklmnop"
	cache := newTokenCache(credentialFunc(func() (MintTokenJSONBody, error) {
		return MintTokenJSONBody{}, nil
	}), DefaultRefreshSkew, func(context.Context, MintTokenJSONBody) (*MintTokenResult, error) {
		return &MintTokenResult{
			tokenResponseFields: tokenResponseFields{AccessToken: token, TokenType: TokenResponseTokenTypeBearer},
			ExpiresIn:           900,
		}, nil
	})
	if _, err := cache.get(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := RedactDiagnosticText("echo " + token); got != "echo [REDACTED]" {
		t.Fatalf("minted token was not registered: %q", got)
	}
}

func TestAuthTransport_HonoursContextWhileWaitingForAMint(t *testing.T) {
	holding := make(chan struct{})
	release := make(chan struct{})
	var firstMint sync.Once
	cache := newTokenCache(
		NewServiceAccountCredential("id", "secret", nil),
		DefaultRefreshSkew,
		func(context.Context, MintTokenJSONBody) (*MintTokenResult, error) {
			firstMint.Do(func() { close(holding) })
			<-release
			return mintedTokenFixture(900), nil
		})

	firstDone := make(chan error, 1)
	go func() {
		_, err := cache.get(t.Context())
		firstDone <- err
	}()
	select {
	case <-holding:
	case <-time.After(time.Second):
		close(release)
		t.Fatal("the first caller did not reach the mint")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	secondDone := make(chan error, 1)
	go func() {
		_, err := cache.get(ctx)
		secondDone <- err
	}()
	var err error
	select {
	case err = <-secondDone:
	case <-time.After(500 * time.Millisecond):
		close(release)
		<-firstDone
		t.Fatal("the second caller stayed blocked after its context expired")
	}
	close(release)
	if firstErr := <-firstDone; firstErr != nil {
		t.Fatalf("the first caller failed: %v", firstErr)
	}

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("get = %v, want context.DeadlineExceeded -- a waiter must not block past its context", err)
	}
	if errors.Unwrap(err) != nil || errors.Is(err, ErrTokenMint) {
		t.Errorf("get = %v, want ctx.Err() as it is: a waiter that gave up says nothing about the credential", err)
	}
}

func TestNew_WithoutCredentialSendsNoAuthorization(t *testing.T) {
	f := &fakeAPI{}
	srv := f.server(t)
	c, err := New(srv.URL)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := c.ListClusterTypesWithResponse(context.Background(), "us-texas-1", nil); err != nil {
		t.Fatalf("read: %v", err)
	}
	if got := f.mints.Load(); got != 0 {
		t.Errorf("mints = %d, want 0 without a credential", got)
	}
	if got, _ := f.authSeen.Load().(string); got != "" {
		t.Errorf("Authorization = %q, want none", got)
	}
}

// A caller that sets its own Authorization header keeps it: the transport must
// not mint over a token someone deliberately supplied.
func TestAuthTransport_LeavesACallerSuppliedHeaderAlone(t *testing.T) {
	f := &fakeAPI{}
	srv := f.server(t)
	c := testClient(t, srv, WithClientOption(WithRequestEditorFn(
		func(_ context.Context, req *http.Request) error {
			req.Header.Set("Authorization", "Bearer caller-supplied")
			return nil
		})))

	if _, err := c.ListClusterTypesWithResponse(context.Background(), "us-texas-1", nil); err != nil {
		t.Fatalf("read: %v", err)
	}
	if got := f.mints.Load(); got != 0 {
		t.Errorf("mints = %d, want 0 when the caller supplied a token", got)
	}
	if got, _ := f.authSeen.Load().(string); got != "Bearer caller-supplied" {
		t.Errorf("Authorization = %q, want the caller's header", got)
	}
}

// Two clients keep two tokens. ADR D4 forbids package-level state; the cache
// belongs to the client, so nothing leaks between them.
func TestTokenCache_IsPerClientNotPackageLevel(t *testing.T) {
	f := &fakeAPI{}
	srv := f.server(t)
	first := testClient(t, srv)
	second := testClient(t, srv)

	for _, c := range []*ClientWithResponses{first, second} {
		if _, err := c.ListClusterTypesWithResponse(context.Background(), "us-texas-1", nil); err != nil {
			t.Fatalf("read: %v", err)
		}
	}
	if got := f.mints.Load(); got != 2 {
		t.Errorf("mints = %d, want 2 -- each client holds its own token", got)
	}
}

func TestNew_Validation(t *testing.T) {
	if _, err := New(""); err == nil {
		t.Error("New(\"\") = nil error, want a missing-endpoint error")
	}
	if _, err := New("https://example.test", WithCredential(nil)); err == nil {
		t.Error("WithCredential(nil) = nil error, want an error")
	}
	if _, err := New("https://example.test", WithRefreshSkew(-time.Second)); err == nil {
		t.Error("WithRefreshSkew(-1s) = nil error, want an error")
	}
	if _, err := New("https://example.test", WithTransport(nil)); err == nil {
		t.Error("WithTransport(nil) = nil error, want an error")
	}
}

func TestTokenCache_SharesFailedMintUntilNextCall(t *testing.T) {
	for _, failure := range []error{errors.New("refused"), context.Canceled} {
		t.Run(failure.Error(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				release := make(chan struct{})
				calls := 0
				cache := newTokenCache(NewAPIKeyCredential("key", nil), DefaultRefreshSkew, func(context.Context, MintTokenJSONBody) (*MintTokenResult, error) {
					calls++
					<-release
					if calls == 1 {
						return nil, failure
					}
					return mintedTokenFixture(900), nil
				})
				get := func(ctx context.Context) <-chan error {
					done := make(chan error, 1)
					go func() { _, err := cache.get(ctx); done <- err }()
					return done
				}
				first := get(t.Context())
				synctest.Wait()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				canceled := get(ctx)
				second, third := get(t.Context()), get(t.Context())
				synctest.Wait()
				cancel()
				if err := <-canceled; err != context.Canceled {
					t.Fatalf("waiter: %v", err)
				}
				close(release)
				for _, result := range []<-chan error{first, second, third} {
					if err := <-result; !errors.Is(err, failure) || !errors.Is(err, ErrTokenMint) {
						t.Errorf("mint: %v, want shared %v", err, failure)
					}
				}
				if calls != 1 {
					t.Errorf("got %d mints for one flight", calls)
				}
				if token, err := cache.get(t.Context()); err != nil || token == "" || calls != 2 {
					t.Errorf("retry: %v, calls %d", err, calls)
				}
			})
		})
	}
}

func TestTokenCache_WaitersRecoverWhenOwnerStops(t *testing.T) {
	for _, mode := range []string{"cancel", "panic"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				owner, cancel := context.WithCancel(t.Context())
				defer cancel()
				attempts := 0
				cache := newTokenCache(NewAPIKeyCredential("key", nil), DefaultRefreshSkew, func(ctx context.Context, _ MintTokenJSONBody) (*MintTokenResult, error) {
					attempts++
					if attempts == 1 {
						<-ctx.Done()
						if mode == "panic" {
							// Exercise an unexpected panic while the mint owns the flight.
							var pending sync.WaitGroup
							pending.Done()
						}
						return nil, ctx.Err()
					}
					return mintedTokenFixture(900), nil
				})
				go func() {
					defer func() {
						if caught := recover(); (caught != nil) != (mode == "panic") {
							t.Errorf("panic: %v", caught)
						}
					}()
					if _, err := cache.get(owner); !errors.Is(err, context.Canceled) {
						t.Errorf("owner: %v", err)
					}
				}()
				synctest.Wait()
				done := make(chan error, 2)
				for range 2 {
					go func() {
						ctx, stop := context.WithTimeout(t.Context(), time.Minute)
						defer stop()
						_, err := cache.get(ctx)
						done <- err
					}()
				}
				synctest.Wait()
				cancel()
				for range 2 {
					if err := <-done; err != nil {
						t.Errorf("live waiter: %v", err)
					}
				}
				if attempts != 2 {
					t.Errorf("mints: %d, want 2", attempts)
				}
			})
		})
	}
}
