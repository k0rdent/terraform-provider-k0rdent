package k0rdent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
	"unicode"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/tlsconfig"
)

// Option configures the client built by New. An option can reject its argument
// and stop construction.
type Option func(*options) error

type options struct {
	cred       Credential
	bearer     string
	httpClient *http.Client
	transport  http.RoundTripper
	skew       time.Duration
	timeout    *time.Duration
	userAgent  string
	clientOpts []ClientOption
}

// WithBearerToken uses a fixed bearer token instead of a credential. The token
// must be printable ASCII without spaces, and it cannot be combined with
// WithCredential.
func WithBearerToken(token string) Option {
	return func(o *options) error {
		if !validBearerToken(token) {
			return errors.New("k0rdent: bearer token must contain printable ASCII without spaces")
		}
		o.bearer = token
		RegisterDiagnosticSecret(token)
		return nil
	}
}

// WithBaseHTTPClient starts from a copy of a caller's HTTP client, keeping its
// transport and settings. A nil client is an error.
func WithBaseHTTPClient(client *http.Client) Option {
	return func(o *options) error {
		if client == nil {
			return errors.New("k0rdent: WithBaseHTTPClient given a nil *http.Client")
		}
		config := *client
		o.httpClient = &config
		return nil
	}
}

// WithCredential mints an access token through the credential and reuses it until
// shortly before it expires. A nil Credential is an error.
func WithCredential(c Credential) Option {
	return func(o *options) error {
		if c == nil {
			return errors.New("k0rdent: WithCredential given a nil Credential")
		}
		o.cred = c
		return nil
	}
}

// WithTransport sets the round tripper beneath authentication. The default is a separate connection pool.
func WithTransport(rt http.RoundTripper) Option {
	return func(o *options) error {
		if rt == nil {
			return errors.New("k0rdent: WithTransport given a nil RoundTripper")
		}
		o.transport = rt
		return nil
	}
}

// WithRefreshSkew sets how long before expiry a cached token is replaced. A
// negative duration is an error.
func WithRefreshSkew(d time.Duration) Option {
	return func(o *options) error {
		if d < 0 {
			return fmt.Errorf("k0rdent: WithRefreshSkew given a negative duration %s", d)
		}
		o.skew = d
		return nil
	}
}

// WithTimeout sets the HTTP client timeout. Zero leaves the timeout to the caller context.
func WithTimeout(d time.Duration) Option {
	return func(o *options) error {
		if d < 0 {
			return fmt.Errorf("k0rdent: WithTimeout given a negative duration %s", d)
		}
		o.timeout = &d
		return nil
	}
}

// WithUserAgent adds a request editor to generated calls, including the token mint.
func WithUserAgent(ua string) Option {
	return func(o *options) error {
		if ua == "" {
			return errors.New("k0rdent: WithUserAgent given an empty string")
		}
		o.userAgent = ua
		return nil
	}
}

// WithClientOption appends generated client options. One that replaces the HTTP
// client or the server URL is rejected when the client is built.
func WithClientOption(opts ...ClientOption) Option {
	return func(o *options) error {
		o.clientOpts = append(o.clientOpts, opts...)
		return nil
	}
}

// New builds a client for the endpoint, leaving any timeout on the HTTP client
// itself. Use NewForSDK when the SDK's attempt budget must share that timeout.
func New(endpoint string, opts ...Option) (*ClientWithResponses, error) {
	client, _, err := newClient(endpoint, false, opts...)
	return client, err
}

// NewForSDK moves the configured HTTP timeout into the SDK's read policy.
// A nil timeout leaves the policy's default. An explicit zero disables the cap.
func NewForSDK(endpoint string, opts ...Option) (*ClientWithResponses, *time.Duration, error) {
	return newClient(endpoint, true, opts...)
}

func newClient(endpoint string, forSDK bool, opts ...Option) (*ClientWithResponses, *time.Duration, error) {
	if endpoint == "" {
		return nil, nil, errors.New("k0rdent: endpoint is required")
	}
	o := options{skew: DefaultRefreshSkew}
	for _, opt := range opts {
		if opt == nil {
			return nil, nil, errors.New("k0rdent: client option is nil")
		}
		if err := opt(&o); err != nil {
			return nil, nil, err
		}
	}

	if o.userAgent != "" {
		o.clientOpts = append(o.clientOpts, WithRequestEditorFn(func(_ context.Context, req *http.Request) error {
			req.Header.Set("User-Agent", o.userAgent)
			return nil
		}))
	}

	httpClient := buildHTTPClient(o)
	var timeout *time.Duration
	if forSDK {
		if o.timeout != nil || httpClient.Timeout > 0 {
			timeout = new(httpClient.Timeout)
		}
		httpClient.Timeout = 0
	}
	origin, err := checkClientOptions(endpoint, httpClient, o.clientOpts)
	if err != nil {
		return nil, nil, err
	}
	registerEndpointPath(origin)

	auth, err := o.authentication(endpoint, origin, httpClient)
	if err != nil {
		return nil, nil, err
	}
	if auth != nil {
		httpClient.Transport = auth
	}

	client, err := NewClientWithResponses(endpoint,
		append([]ClientOption{WithHTTPClient(httpClient)}, o.clientOpts...)...)
	if err != nil {
		return nil, nil, fmt.Errorf("k0rdent: build client: %w", err)
	}
	return client, timeout, nil
}

func (o options) authentication(endpoint string, origin *url.URL, client *http.Client) (*authTransport, error) {
	if o.bearer != "" {
		if o.cred != nil {
			return nil, errors.New("k0rdent: choose either WithBearerToken or WithCredential")
		}
		token := func(context.Context) (string, error) { return o.bearer, nil }
		return &authTransport{base: client.Transport, origin: origin, token: token}, nil
	}
	if o.cred == nil {
		return nil, nil
	}

	// Copy the client before adding authentication so the mint stays anonymous.
	minterClient := *client
	minter, err := NewClientWithResponses(endpoint,
		append([]ClientOption{WithHTTPClient(&minterClient)}, o.clientOpts...)...)
	if err != nil {
		return nil, fmt.Errorf("k0rdent: build token client: %w", err)
	}
	cache := newTokenCache(o.cred, o.skew, mintWith(minter))
	return &authTransport{base: client.Transport, origin: origin, token: cache.getOrReport, reject: cache.reject}, nil
}

func buildHTTPClient(o options) *http.Client {
	client := o.httpClient
	if client == nil {
		client = &http.Client{Transport: o.transport}
	}
	if o.transport != nil {
		client.Transport = o.transport
	}
	if client.Transport == nil {
		client.Transport = ownPool()
	}
	if o.timeout != nil {
		client.Timeout = *o.timeout
	}
	base := client.Transport
	if paced, ok := base.(hardwareMintTransport); ok {
		paced.base = NewCredentialTransport(paced.base)
		base = paced
	} else {
		base = PaceHardwareMints(NewCredentialTransport(base), os.Getenv)
	}
	client.Transport = &redirectTransport{base: base}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return client
}

// ErrResponseBodyLimit marks a response that exceeded its byte limit.
var ErrResponseBodyLimit = errors.New("response body limit exceeded")

const maxResponseBodyBytes = 32 << 20

func limitResponseBody(req *http.Request, resp *http.Response) *http.Response {
	if resp == nil || resp.Body == nil || resp.Body == http.NoBody {
		return resp
	}
	if _, limited := resp.Body.(*boundedResponseBody); limited {
		return resp
	}
	operation, ok := OperationIDFromContext(req.Context())
	if !ok {
		operation = req.Method + " " + req.URL.EscapedPath()
	}
	resp.Body = &boundedResponseBody{ReadCloser: resp.Body, operation: operation, remaining: maxResponseBodyBytes}
	return resp
}

type boundedResponseBody struct {
	io.ReadCloser
	operation string
	remaining int
}

// Read reports ErrResponseBodyLimit when the response contains bytes past the limit.
func (b *boundedResponseBody) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if b.remaining > 0 {
		n, err := b.ReadCloser.Read(p[:min(len(p), b.remaining)])
		b.remaining -= n
		return n, err
	}
	if b.remaining == 0 {
		var probe [1]byte
		if n, err := b.ReadCloser.Read(probe[:]); n == 0 {
			return 0, err
		}
		b.remaining = -1
	}
	return 0, fmt.Errorf("%s: response body exceeds the %d byte limit: %w",
		b.operation, maxResponseBodyBytes, ErrResponseBodyLimit)
}

// A generated option can replace the authenticated doer or change the destination. Verify both on a scratch client.
func checkClientOptions(endpoint string, own HttpRequestDoer, opts []ClientOption) (*url.URL, error) {
	scratch := Client{Server: endpoint, Client: own}
	for _, opt := range opts {
		if opt == nil {
			return nil, errors.New("k0rdent: generated client option is nil")
		}
		if err := opt(&scratch); err != nil {
			return nil, fmt.Errorf("k0rdent: client option: %w", err)
		}
	}
	if scratch.Client != own {
		return nil, errors.New("k0rdent: a client option replaced the HTTP client, which would drop " +
			"the credential. Use WithTransport for a proxy, TLS or a test server, and " +
			"WithTimeout for a timeout")
	}
	return checkEndpoint(scratch.Server)
}

// Allow plain HTTP only for the loopback fake, since mint requests carry credentials.
func checkEndpoint(endpoint string) (*url.URL, error) {
	u, err := url.Parse(endpoint)
	if err == nil && hasControlCharacter(u.Path) || err != nil && hasControlCharacter(endpoint) {
		return nil, fmt.Errorf("k0rdent: endpoint %q contains a literal or percent-encoded control character", endpoint)
	}
	if err != nil {
		return nil, fmt.Errorf("k0rdent: endpoint %q is not a URL: %w", endpoint, err)
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return nil, fmt.Errorf("k0rdent: endpoint %q must be an absolute https:// URL", endpoint)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("k0rdent: endpoint %q has no host", endpoint)
	}
	if u.Scheme == "http" && !IsLoopbackHost(u.Hostname()) {
		return nil, fmt.Errorf("k0rdent: endpoint %q is http, and the credential would cross the wire "+
			"in cleartext. Use https. http is accepted only for a loopback address", endpoint)
	}
	return u, nil
}

func hasControlCharacter(value string) bool {
	return strings.ContainsFunc(value, unicode.IsControl)
}

// IsLoopbackHost recognizes localhost without consulting DNS, including its
// case and trailing-dot variants. It decides both where cleartext http is
// allowed and which hosts never go through a proxy.
func IsLoopbackHost(host string) bool {
	if strings.EqualFold(strings.TrimSuffix(host, "."), "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// SkipProxyForLoopback sends every host IsLoopbackHost accepts directly and
// leaves the rest to proxy. ProxyFromEnvironment bypasses only the exact
// lowercase localhost, so http://localhost.:8443 or http://LocalHost:8443
// would otherwise hand the credential to HTTP_PROXY in cleartext.
func SkipProxyForLoopback(proxy func(*http.Request) (*url.URL, error)) func(*http.Request) (*url.URL, error) {
	return func(req *http.Request) (*url.URL, error) {
		if IsLoopbackHost(req.URL.Hostname()) || proxy == nil {
			return nil, nil
		}
		return proxy(req)
	}
}

type requestMethodKey struct{}

type requestMethodTracker struct{ method string }

// TrackRequestMethod records the method that reaches the owned HTTP transport.
func TrackRequestMethod(ctx context.Context) (context.Context, func() string) {
	tracker := new(requestMethodTracker)
	return context.WithValue(ctx, requestMethodKey{}, tracker), func() string { return tracker.method }
}

func ownPool() http.RoundTripper {
	return NewPlatformTransport(http.DefaultTransport)
}

// NewPlatformTransport gives the caller a separate pool with the platform TLS
// policy and direct loopback connections. It clones an HTTP transport or uses
// Go's default transport settings when base is another kind of round tripper.
func NewPlatformTransport(base http.RoundTripper) *http.Transport {
	var pool *http.Transport
	if transport, ok := base.(*http.Transport); ok {
		pool = transport.Clone()
	} else {
		pool = goDefaultTransport()
	}
	pool.Proxy = SkipProxyForLoopback(pool.Proxy)
	pool.TLSClientConfig = tlsconfig.New(pool.TLSClientConfig)
	return pool
}

func goDefaultTransport() *http.Transport {
	return &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
}

const mintTokenOperation = "mintToken"

// mintWith retains HTTP metadata without exposing a failed success response's credentials.
func mintWith(c *ClientWithResponses) func(context.Context, MintTokenJSONBody) (*MintTokenResult, error) {
	return func(ctx context.Context, body MintTokenJSONBody) (*MintTokenResult, error) {
		resp, err := c.MintToken(ctx, body)
		if err != nil {
			return nil, mintIOError(ctx, err)
		}
		defer resp.Body.Close()
		responseBody, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, mintResponseErrorWithCause(resp, fmt.Errorf("could not read the token response: %w", mintIOError(ctx, err)))
		}
		return DecodeMintResponse(resp, responseBody)
	}
}

// DecodeMintResponse validates a token answer without retaining its credential-bearing body.
func DecodeMintResponse(resp *http.Response, body []byte) (*MintTokenResult, error) {
	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return nil, mintResponseErrorWithCause(resp, errors.New("token endpoint should answer 200 OK"))
		}
		return nil, mintResponseError(resp, body)
	}
	if !IsJSONMediaType(resp.Header.Get("Content-Type")) {
		return nil, mintResponseErrorWithCause(resp, errors.New("token response did not have a JSON content type"))
	}
	var token *MintTokenResult
	if err := json.Unmarshal(body, &token); err != nil || token == nil {
		if err == nil {
			err = errors.New("token endpoint returned null")
		}
		return nil, mintResponseErrorWithCause(resp, err)
	}
	if err := token.CheckAccessToken(); err != nil {
		return nil, mintResponseErrorWithCause(resp, err)
	}
	return token, nil
}

func mintResponseError(resp *http.Response, body []byte) *APIError {
	return NewAPIErrorForOperation(resp, body, mintTokenOperation)
}

func mintResponseErrorWithCause(resp *http.Response, cause error) error {
	cause = safeMintResponseCause(cause)
	failure := NewAPIErrorWithMessage(resp, nil, mintTokenOperation, cause.Error())
	return errors.Join(failure, cause)
}

func safeMintResponseCause(cause error) error {
	var typeError *json.UnmarshalTypeError
	if errors.As(cause, &typeError) {
		return fmt.Errorf("json: cannot unmarshal into Go struct field %s of type %s", typeError.Field, typeError.Type)
	}
	var syntaxError *json.SyntaxError
	if errors.As(cause, &syntaxError) {
		if cause.Error() == "unexpected end of JSON input" {
			return fmt.Errorf("unexpected end of JSON input at byte offset %d", syntaxError.Offset)
		}
		return fmt.Errorf("invalid JSON at byte offset %d", syntaxError.Offset)
	}
	return cause
}

func mintIOError(ctx context.Context, err error) error {
	if errors.Is(context.Cause(ctx), ErrAttemptTimeout) && errors.Is(err, context.DeadlineExceeded) {
		attempt, id := RequestFailureIDs(err)
		return WithRequestFailure(ErrAttemptTimeout, attempt, id)
	}
	return err
}

// IsJSONMediaType reports whether a Content-Type is application/json or a
// structured suffix such as application/problem+json.
func IsJSONMediaType(value string) bool {
	mediaType, _, err := mime.ParseMediaType(value)
	return err == nil && (mediaType == "application/json" || strings.HasSuffix(mediaType, "+json"))
}
