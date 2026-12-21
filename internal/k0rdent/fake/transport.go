package fake

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"time"
)

const transportPort = "80"

// Options controls the in-process fake.
type Options struct {
	// TokenLifetime is a whole number of seconds. Zero uses 15 minutes.
	TokenLifetime time.Duration
}

// Transport serves an isolated copy of the provider fake without a listener.
type Transport struct {
	handler http.Handler
	secret  string
}

// New starts an in-process fake with strict OpenAPI request validation.
func New(options Options) (*Transport, error) {
	lifetime := options.TokenLifetime
	if lifetime == 0 {
		lifetime = defaultTokenLifetime
	}
	if lifetime < time.Second || lifetime%time.Second != 0 {
		return nil, errors.New("fake API token lifetime must be a positive whole number of seconds")
	}
	secrets, err := newRunSecrets()
	if err != nil {
		return nil, err
	}
	validate, err := contractRequests()
	if err != nil {
		return nil, err
	}
	secrets.issued = &issuedTokens{lifetime: lifetime, live: map[string]accessGrant{}}
	return &Transport{
		handler: newHandlerWithLog(newState(), secrets, transportPort, nil, nil, validate),
		secret:  secrets.ClientSecret,
	}, nil
}

// Endpoint is the base URL callers pass along with this transport.
func (t *Transport) Endpoint() string { return "http://127.0.0.1:" + transportPort }

// ServiceAccount returns the fake's client ID and the per-instance secret.
func (t *Transport) ServiceAccount() (id, secret string) { return wantClientID, t.secret }

// RoundTrip calls the provider fake's handlers directly.
func (t *Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		defer req.Body.Close()
	}
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	if req.URL.Scheme != "http" || req.URL.Host != "127.0.0.1:"+transportPort {
		return nil, errors.New("request does not use the fake API endpoint")
	}
	request := req.Clone(req.Context())
	if request.Host == "" {
		request.Host = request.URL.Host
	}
	if req.Body == nil {
		// Handlers receive http.NoBody for an empty server request.
		request.Body = http.NoBody
	} else if req.Body != http.NoBody {
		// Validation may close its reader before the handler reads the replay.
		request.Body = io.NopCloser(req.Body)
	}
	recorder := httptest.NewRecorder()
	t.handler.ServeHTTP(recorder, request)
	response := recorder.Result()
	response.Request = req
	return response, nil
}
