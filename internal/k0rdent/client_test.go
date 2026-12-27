package k0rdent

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestClientLimitsResponseBodiesBeforeParsing(t *testing.T) {
	for _, tc := range []struct {
		name      string
		operation string
		status    int
	}{
		{"generated success", "listClusterTypes", http.StatusOK},
		{"generated refusal", "listClusterTypes", http.StatusBadRequest},
		{"token mint", "mintToken", http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkResponseBodyLimit(t, tc.operation, tc.status)
		})
	}
}

func checkResponseBodyLimit(t *testing.T, operation string, status int) {
	t.Helper()
	const limit = 32 << 20
	body := &oversizedResponse{left: limit + 2}
	transport := schemeRecorder(func(req *http.Request) *http.Response {
		if op, _ := OperationIDFromContext(req.Context()); op != operation {
			t.Errorf("sent %s, want %s", op, operation)
		}
		return &http.Response{StatusCode: status, Body: body, ContentLength: -1}
	})
	opts := []Option{WithTransport(transport)}
	if operation == "mintToken" {
		opts = append(opts, WithCredential(NewAPIKeyCredential("test-key", nil)))
	}
	client, err := New("https://example.test", opts...)
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.ListClusterTypesWithResponse(t.Context(), "us-texas-1", nil)
	if err == nil || !strings.Contains(err.Error(), operation) || !strings.Contains(err.Error(), "33554432 byte limit") {
		t.Errorf("response error = %v, want %s and the 33554432 byte limit", err, operation)
	}
	if body.left != 1 || !body.closed {
		t.Errorf("oversize body has %d unread bytes and closed = %v, want 1 and true", body.left, body.closed)
	}
}

type oversizedResponse struct {
	left   int
	closed bool
}

func (b *oversizedResponse) Read(p []byte) (int, error) {
	if b.left == 0 {
		return 0, io.EOF
	}
	n := min(len(p), b.left)
	clear(p[:n])
	b.left -= n
	return n, nil
}

func (b *oversizedResponse) Close() error {
	b.closed = true
	return nil
}

func TestRedactDiagnosticStaticTokenRegistration(t *testing.T) {
	freshDiagnosticSecrets(t)
	const token = "static-sdk-token-0123456789abcdef"
	if _, err := New("https://example.test", WithBearerToken(token)); err != nil {
		t.Fatal(err)
	}
	if got := RedactDiagnosticText("echo " + token); got != "echo [REDACTED]" {
		t.Fatalf("static token was not registered: %q", got)
	}
}

// elsewhere is the host a redirect points at. It records what reached it, so a
// test can say the secret or the token never did.
type elsewhere struct {
	hits atomic.Int64
	seen atomic.Value // last body and Authorization header, as one string
}

func (e *elsewhere) server(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.hits.Add(1)
		body, _ := io.ReadAll(r.Body)
		e.seen.Store(r.Header.Get("Authorization") + " " + string(body))
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (e *elsewhere) assertUntouched(t *testing.T) {
	t.Helper()
	if n := e.hits.Load(); n != 0 {
		seen, _ := e.seen.Load().(string)
		t.Errorf("the redirect target was reached %d time(s), last with %q", n, seen)
	}
}

// A 307 replays the method and body, and the mint's body is the client secret.
// Following it hands the secret to whatever host the Location names.
func TestNew_MintRefusesA307(t *testing.T) {
	target := &elsewhere{}
	to := target.server(t)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Kong-Request-Id", "rid-307")
		http.Redirect(w, r, to.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(origin.Close)

	_, err := testClient(t, origin).ListClusterTypesWithResponse(context.Background(), "us-texas-1", nil)
	if err == nil {
		t.Fatal("the call succeeded, want the refused redirect as its error")
	}
	target.assertUntouched(t)
	for _, want := range []string{"307", to.URL, "rid-307"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %q", err, want)
		}
	}
}

// A 308 on an API call is the same replay with the bearer token on it: the
// authenticating transport sees the follow-up as a fresh request and stamps it.
func TestNew_APICallRefusesA308(t *testing.T) {
	target := &elsewhere{}
	to := target.server(t)
	var mints atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/regions/global/auth/token", func(w http.ResponseWriter, _ *http.Request) {
		mints.Add(1)
		mintOK(w)
	})
	mux.HandleFunc("GET /v1/regions/{region}/compute/cluster-types", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, to.URL+r.URL.Path, http.StatusPermanentRedirect)
	})
	origin := httptest.NewServer(mux)
	t.Cleanup(origin.Close)

	_, err := testClient(t, origin).ListClusterTypesWithResponse(context.Background(), "us-texas-1", nil)
	if err == nil {
		t.Fatal("the call succeeded, want the refused redirect as its error")
	}
	if n := mints.Load(); n != 1 {
		t.Fatalf("mints = %d, want 1 before the read", n)
	}
	target.assertUntouched(t)
	if !strings.Contains(err.Error(), "308") {
		t.Errorf("error %q does not name the 308", err)
	}
}

// mintOK answers a mint the way the token endpoint does.
func mintOK(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"access_token":"token-1","token_type":"Bearer","expires_in":900}`)
}

// countingServer serves the cluster-types read and counts the connections
// dialled to it.
func countingServer(t *testing.T) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var opened atomic.Int64
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"clusterTypes": []any{}})
	}))
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			opened.Add(1)
		}
	}
	srv.Start()
	t.Cleanup(srv.Close)
	return srv, &opened
}

func read(t *testing.T, c *ClientWithResponses) {
	t.Helper()
	r, err := c.ListClusterTypesWithResponse(context.Background(), "us-texas-1", nil)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if r.StatusCode() != http.StatusOK {
		t.Fatalf("read: status %d", r.StatusCode())
	}
}

// Two clients hold two pools. On a shared one the second client would pick up
// the first one's idle connection rather than dialling its own.
func TestNew_ClientsDoNotShareAConnectionPool(t *testing.T) {
	srv, opened := countingServer(t)
	for range 2 {
		c, err := New(srv.URL)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		read(t, c)
	}
	if got := opened.Load(); got != 2 {
		t.Errorf("two clients dialled %d connection(s), want 2, one each", got)
	}
}

// Closing http.DefaultTransport's idle connections, which httptest.Server.Close
// does on every call, leaves a client's connections alone. A request that had
// just picked one up from the shared pool fails with "http:
// CloseIdleConnections called", and a POST is not replayed after that.
func TestNew_SurvivesTheSharedPoolClosing(t *testing.T) {
	shared, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		t.Skip("http.DefaultTransport is not an *http.Transport in this process")
	}
	srv, opened := countingServer(t)
	c, err := New(srv.URL)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	read(t, c)
	before := opened.Load()
	shared.CloseIdleConnections()
	read(t, c)
	if after := opened.Load(); after != before {
		t.Errorf("the client dialled again after the shared pool closed its idle connections, " +
			"so its connection was in that pool")
	}
}

func TestCredentialDownloadDoesNotReplayOnAReusedConnection(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch calls.Add(1) {
		case 1:
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"clusterTypes":[]}`)
		case 2:
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			_ = conn.Close()
		default:
			w.Header().Set("Content-Type", "application/yaml")
			_, _ = io.WriteString(w, "apiVersion: v1\nkind: Config\n")
		}
	}))
	defer server.Close()
	client, err := New(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	wire := client.ClientInterface.(*Client)
	response, err := wire.ListClusterTypes(t.Context(), "us-texas-1", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	response, err = wire.GetClusterKubeconfig(t.Context(), "us-texas-1", "demo", "example")
	if response != nil {
		_ = response.Body.Close()
	}
	if err == nil || calls.Load() != 2 {
		t.Fatalf("dropped credential download made %d requests and returned %v, want one failed request", calls.Load(), err)
	}
}

func TestNew_DefaultTransportCanNegotiateHybridKeyExchange(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"clusterTypes":[]}`)
	}))
	server.TLS = &tls.Config{
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.X25519MLKEM768},
	}
	server.StartTLS()
	t.Cleanup(server.Close)

	client, err := New(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	trustLoopbackTLS(t, client, server)
	read(t, client)
}

func TestNew_DefaultTransportCanReachATLS12HTTPSProxy(t *testing.T) {
	const endpoint = "https://api.example.test"

	var connect atomic.Uint32
	proxy := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect && r.Host == "api.example.test:443" {
			connect.Store(uint32(r.TLS.Version))
		}
		// Stop at CONNECT. The fixture never forwards traffic.
		w.WriteHeader(http.StatusBadGateway)
	}))
	proxy.TLS = &tls.Config{MinVersion: tls.VersionTLS12, MaxVersion: tls.VersionTLS12}
	proxy.StartTLS()
	t.Cleanup(proxy.Close)
	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		name        string
		floor       uint16
		wantConnect uint32
	}{
		{name: "default transport", wantConnect: tls.VersionTLS12},
		{name: "TLS 1.3 floor", floor: tls.VersionTLS13},
	} {
		t.Run(test.name, func(t *testing.T) {
			connect.Store(0)
			client, err := New(endpoint)
			if err != nil {
				t.Fatal(err)
			}
			transport := trustLoopbackTLS(t, client, proxy)
			transport.Proxy = http.ProxyURL(proxyURL)
			if test.floor != 0 {
				transport.TLSClientConfig.MinVersion = test.floor
			}

			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			_, err = client.ListClusterTypesWithResponse(ctx, "us-texas-1", nil)
			if version := connect.Load(); err == nil || version != test.wantConnect {
				t.Fatalf("CONNECT used TLS version %#x, error %v, want version %#x and a failed request",
					version, err, test.wantConnect)
			}
		})
	}
}

func TestNew_DefaultTransportRefusesTLS12CBC(t *testing.T) {
	server := httptest.NewUnstartedServer(http.NotFoundHandler())
	server.TLS = &tls.Config{
		MinVersion: tls.VersionTLS12, MaxVersion: tls.VersionTLS12,
		CipherSuites: []uint16{tls.TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA},
	}
	server.StartTLS()
	t.Cleanup(server.Close)

	client, err := New(server.URL, WithTimeout(5*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	trustLoopbackTLS(t, client, server)
	_, err = client.ListClusterTypesWithResponse(t.Context(), "us-texas-1", nil)
	if err == nil || !strings.Contains(err.Error(), "tls: handshake failure") {
		t.Errorf("CBC-only TLS server returned %v, want a handshake failure", err)
	}
}

func trustLoopbackTLS(t *testing.T, client *ClientWithResponses, server *httptest.Server) *http.Transport {
	t.Helper()
	base := clientBaseTransport(t, client)
	transport, ok := base.(*http.Transport)
	if !ok {
		t.Fatalf("default transport = %T, want *http.Transport", base)
	}
	t.Cleanup(transport.CloseIdleConnections)

	// Trust the loopback server while keeping the transport's other TLS settings.
	config := transport.TLSClientConfig.Clone()
	if config == nil {
		config = &tls.Config{}
	}
	config.RootCAs = x509.NewCertPool()
	config.RootCAs.AddCert(server.Certificate())
	transport.TLSClientConfig = config
	return transport
}

func clientBaseTransport(t *testing.T, client *ClientWithResponses) http.RoundTripper {
	t.Helper()
	wire := client.ClientInterface.(*Client)
	httpClient := wire.Client.(*http.Client)
	redirects := httpClient.Transport.(*redirectTransport)
	credentials, ok := redirects.base.(*credentialTransport)
	if !ok {
		t.Fatalf("redirect transport base = %T, want *credentialTransport", redirects.base)
	}
	return credentials.base
}

func useWrappedDefaultTransport(t *testing.T) {
	t.Helper()
	previous := http.DefaultTransport
	transport := previous.(*http.Transport).Clone()
	t.Cleanup(transport.CloseIdleConnections)
	t.Cleanup(func() { http.DefaultTransport = previous })
	http.DefaultTransport = struct{ http.RoundTripper }{transport}
}

func TestNewForSDK_WrappedDefaultUsesAEADCipherSuites(t *testing.T) {
	useWrappedDefaultTransport(t)
	client, _, err := NewForSDK("https://example.test")
	if err != nil {
		t.Fatal(err)
	}
	base := clientBaseTransport(t, client)
	pool, ok := base.(*http.Transport)
	if !ok || pool.TLSClientConfig == nil {
		t.Fatalf("SDK transport is %T with no owned TLS config, want a pool with AEAD-only TLS 1.2 cipher suites", base)
	}
	want := []uint16{
		tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256,
		tls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384,
		tls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256,
		tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
		tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
		tls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256,
	}
	if got := pool.TLSClientConfig.CipherSuites; !slices.Equal(got, want) {
		t.Errorf("SDK TLS 1.2 cipher suites = %x, want %x", got, want)
	}
}

// The User-Agent goes on the mint as well as the API call, so a server-side
// log can say which consumer and version spent a mint.
func TestWithUserAgent_ReachesTheMintAndTheCall(t *testing.T) {
	var mintUA, readUA atomic.Value
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/regions/global/auth/token", func(w http.ResponseWriter, r *http.Request) {
		mintUA.Store(r.Header.Get("User-Agent"))
		mintOK(w)
	})
	mux.HandleFunc("GET /v1/regions/{region}/compute/cluster-types", func(w http.ResponseWriter, r *http.Request) {
		readUA.Store(r.Header.Get("User-Agent"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"clusterTypes":[]}`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	read(t, testClient(t, srv, WithUserAgent("terraform-provider-k0rdent/1.2.3")))
	for name, v := range map[string]*atomic.Value{"mint": &mintUA, "read": &readUA} {
		if got, _ := v.Load().(string); got != "terraform-provider-k0rdent/1.2.3" {
			t.Errorf("%s User-Agent = %q, want the configured one", name, got)
		}
	}
}

// A caller's WithHTTPClient would replace the client New built, auth transport
// and all, and every request would go out with no token and no error to say
// why. New refuses it instead and names the options that do the same job.
func TestNew_RefusesAReplacementHTTPClient(t *testing.T) {
	f := &fakeAPI{}
	srv := f.server(t)
	c, err := New(srv.URL,
		WithCredential(NewServiceAccountCredential("sa-tf@vendor.iam", "k0r_secret", nil)),
		WithClientOption(WithHTTPClient(&http.Client{Transport: &http.Transport{}})))
	if err == nil {
		// Show what the client would have done, which is the reason for the refusal.
		_, _ = c.ListClusterTypesWithResponse(context.Background(), "us-texas-1", nil)
		auth, _ := f.authSeen.Load().(string)
		t.Fatalf("New accepted WithHTTPClient: %d mint(s), read sent Authorization %q", f.mints.Load(), auth)
	}
	if !strings.Contains(err.Error(), "WithTransport") {
		t.Errorf("error %q does not point at WithTransport", err)
	}
}

// Wrapping the doer New built is a replacement too: the wrapper is what the
// generated constructor keeps, and New cannot see whether it still calls
// through. New refuses it rather than guess.
func TestNew_RefusesAWrappedHTTPClient(t *testing.T) {
	wrap := func(c *Client) error {
		inner := c.Client
		if inner == nil {
			return errors.New("option saw no doer to wrap")
		}
		c.Client = wrappedDoer{inner}
		return nil
	}
	_, err := New("https://api.example.test",
		WithCredential(NewServiceAccountCredential("sa-tf@vendor.iam", "k0r_secret", nil)),
		WithClientOption(wrap))
	if err == nil {
		t.Fatal("New accepted an option that wraps the doer")
	}
	if !strings.Contains(err.Error(), "replaced the HTTP client") {
		t.Errorf("error %q does not say the option replaced the HTTP client", err)
	}
}

type wrappedDoer struct{ inner HttpRequestDoer }

func (w wrappedDoer) Do(req *http.Request) (*http.Response, error) { return w.inner.Do(req) }

// The mint sends the client secret in its body, so New takes an absolute
// https URL, or http only to this machine, where the local fake runs.
func TestNew_ValidatesTheEndpoint(t *testing.T) {
	for _, tc := range []struct {
		endpoint string
		ok       bool
	}{
		{"https://api.k0rdent.example", true},
		{"https://api.k0rdent.example/base", true},
		{"http://127.0.0.1:8080", true},
		{"http://localhost:8080", true},
		{"http://LocalHost:8080", true},
		{"http://localhost.:8080", true},
		{"http://[::1]:8080", true},
		{"", false},
		{"api.k0rdent.example", false},
		{"://api.k0rdent.example", false},
		{"ftp://api.k0rdent.example", false},
		{"https://", false},
		{"http://api.k0rdent.example", false},
		{"http://10.0.0.5", false},
		{"http://localhost.example.com", false},
		{"http://localhost..:8080", false},
	} {
		_, err := New(tc.endpoint)
		if (err == nil) != tc.ok {
			t.Errorf("New(%q) error = %v, want ok = %v", tc.endpoint, err, tc.ok)
		}
	}
}

func TestCheckEndpointRefusesControlCharacters(t *testing.T) {
	t.Parallel()

	for _, endpoint := range []string{
		"https://api.k0rdent.example/base%00",
		"https://api.k0rdent.example/base%0a",
		"https://api.k0rdent.example/base%7f",
		"https://api.k0rdent.example/base\t",
	} {
		u, err := checkEndpoint(endpoint)
		if err == nil {
			t.Errorf("checkEndpoint(%q) = %q, want a refusal", endpoint, u)
			continue
		}
		if !strings.Contains(err.Error(), "control character") {
			t.Errorf("checkEndpoint(%q) error %q doesn't name the control character", endpoint, err)
		}
	}
}

// Go's proxy environment is process-wide and cached. Run the request in a
// fresh process so HTTP_PROXY is known to come from this test.
func TestNew_LocalhostTrailingDotBypassesProxy(t *testing.T) {
	const helper = "K0RDENT_LOOPBACK_PROXY_HELPER"
	if os.Getenv(helper) == "1" {
		// Resolve the fully qualified localhost name explicitly so local DNS
		// doesn't decide whether this test can exercise proxy selection.
		transport := ownPool().(*http.Transport)
		dial := transport.DialContext
		transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
			if host, port, err := net.SplitHostPort(address); err == nil && host == "localhost." {
				address = net.JoinHostPort("127.0.0.1", port)
			}
			return dial(ctx, network, address)
		}
		c, err := New(os.Getenv("K0RDENT_LOOPBACK_ENDPOINT"),
			WithCredential(NewServiceAccountCredential("sa-tf@vendor.iam", "k0r_secret", nil)),
			WithTransport(transport))
		if err != nil {
			t.Fatal(err)
		}
		read(t, c)
		return
	}

	api := func(mints, reads *atomic.Int64) http.Handler {
		mux := http.NewServeMux()
		mux.HandleFunc("POST /v1/regions/global/auth/token", func(w http.ResponseWriter, _ *http.Request) {
			mints.Add(1)
			mintOK(w)
		})
		mux.HandleFunc("GET /v1/regions/{region}/compute/cluster-types", func(w http.ResponseWriter, _ *http.Request) {
			reads.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"clusterTypes":[]}`)
		})
		return mux
	}
	var originMints, originReads atomic.Int64
	origin := httptest.NewServer(api(&originMints, &originReads))
	t.Cleanup(origin.Close)
	var proxyHits atomic.Int64
	var proxyBody atomic.Value
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		body, _ := io.ReadAll(r.Body)
		if strings.HasSuffix(r.URL.Path, "/auth/token") {
			proxyBody.Store(string(body))
		}
		api(new(atomic.Int64), new(atomic.Int64)).ServeHTTP(w, r)
	}))
	t.Cleanup(proxy.Close)

	for _, name := range []string{"HTTP_PROXY", "http_proxy"} {
		t.Setenv(name, proxy.URL)
	}
	for _, name := range []string{"NO_PROXY", "no_proxy"} {
		t.Setenv(name, "")
	}
	t.Setenv(helper, "1")
	t.Setenv("K0RDENT_LOOPBACK_ENDPOINT", strings.Replace(origin.URL, "127.0.0.1", "localhost.", 1))
	cmd := exec.Command(os.Args[0], "-test.run=^TestNew_LocalhostTrailingDotBypassesProxy$")
	cmd.Env = os.Environ()
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("the loopback request failed: %v\n%s", err, output)
	}
	if got := proxyHits.Load(); got != 0 {
		body, _ := proxyBody.Load().(string)
		t.Errorf("the proxy received %d requests, want none. Last body: %q", got, body)
	}
	if got := originMints.Load(); got != 1 {
		t.Errorf("the origin received %d mints, want one", got)
	}
	if got := originReads.Load(); got != 1 {
		t.Errorf("the origin received %d reads, want one", got)
	}
}

// Run in a fresh process before Go caches the proxy environment.
func TestNewForSDK_WrappedDefaultBypassesLoopbackProxy(t *testing.T) {
	const endpointEnv = "K0RDENT_SDK_LOOPBACK_ENDPOINT"
	if endpoint := os.Getenv(endpointEnv); endpoint != "" {
		checkWrappedDefaultLoopbackRequest(t, endpoint)
		return
	}
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(origin.Close)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Test-Proxy", "hit")
		w.WriteHeader(http.StatusBadGateway)
	}))
	t.Cleanup(proxy.Close)
	t.Setenv("HTTP_PROXY", proxy.URL)
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	t.Setenv("REQUEST_METHOD", "")
	t.Setenv(endpointEnv, strings.Replace(origin.URL, "127.0.0.1", "localhost.", 1))
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestNewForSDK_WrappedDefaultBypassesLoopbackProxy$")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("isolated loopback request: %v\n%s", err, output)
	}
}

func checkWrappedDefaultLoopbackRequest(t *testing.T, endpoint string) {
	t.Helper()
	useWrappedDefaultTransport(t)
	client, _, err := NewForSDK(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	if pool, ok := clientBaseTransport(t, client).(*http.Transport); ok {
		t.Cleanup(pool.CloseIdleConnections)
		dial := pool.DialContext
		pool.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
			address = strings.Replace(address, "localhost.:", "127.0.0.1:", 1)
			return dial(ctx, network, address)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	resp, err := client.ListClusterTypes(ctx, "us-texas-1", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.Header.Get("X-Test-Proxy") == "hit" {
		t.Fatal("the proxy fixture received the SDK request for the loopback endpoint")
	}
	if resp.StatusCode != http.StatusNoContent {
		t.Errorf("loopback request returned HTTP %d, want %d from the origin", resp.StatusCode, http.StatusNoContent)
	}
}

// The kubeconfig download pool is a clone of the caller's transport, and it
// sends cluster credentials, so it keeps every loopback spelling the endpoint
// check accepts off the proxy and leaves other hosts to the caller's proxy.
func TestCredentialTransport_LoopbackBypassesProxy(t *testing.T) {
	proxyURL, _ := url.Parse("http://proxy.example:3128")
	base := &http.Transport{Proxy: http.ProxyURL(proxyURL)}
	pool := NewCredentialTransport(base).(*credentialTransport).credential
	for endpoint, want := range map[string]*url.URL{
		"http://localhost:8443":       nil,
		"http://localhost.:8443":      nil,
		"http://LocalHost:8443":       nil,
		"http://127.0.0.2:8443":       nil,
		"http://[::1]:8443":           nil,
		"https://api.k0rdent.example": proxyURL,
		"http://localhost.example":    proxyURL,
	} {
		req, err := http.NewRequest(http.MethodGet, endpoint, nil)
		if err != nil {
			t.Fatal(err)
		}
		got, err := pool.Proxy(req)
		if err != nil || fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("proxy for %s = %v (%v), want %v", endpoint, got, err, want)
		}
	}
}

// WithBaseURL moves the client after New has seen the endpoint, so the check
// applies to where requests actually go.
func TestNew_ValidatesABaseURLOverride(t *testing.T) {
	_, err := New("https://api.k0rdent.example", WithClientOption(WithBaseURL("http://api.k0rdent.example")))
	if err == nil || !strings.Contains(err.Error(), "cleartext") {
		t.Errorf("error %v, want the cleartext refusal", err)
	}
}

// redirectingAPI mints normally and answers the read with a redirect to to.
func redirectingAPI(t *testing.T, status int, to string, tls bool) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/regions/global/auth/token", func(w http.ResponseWriter, _ *http.Request) { mintOK(w) })
	mux.HandleFunc("GET /v1/regions/{region}/compute/cluster-types", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, to+r.URL.Path, status)
	})
	var srv *httptest.Server
	if tls {
		srv = httptest.NewTLSServer(mux)
	} else {
		srv = httptest.NewServer(mux)
	}
	t.Cleanup(srv.Close)
	return srv
}

func TestNew_APICallRefusesRedirectsToAnotherHost(t *testing.T) {
	for _, status := range []int{
		http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther,
		http.StatusTemporaryRedirect, http.StatusPermanentRedirect,
	} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			target := &elsewhere{}
			to := target.server(t)
			origin := redirectingAPI(t, status, to.URL, false)
			if _, err := testClient(t, origin).ListClusterTypesWithResponse(t.Context(), "us-texas-1", nil); err == nil {
				t.Fatal("the call succeeded, want the refused redirect as its error")
			}
			target.assertUntouched(t)
		})
	}
}

// An https endpoint redirecting to http would put the token on the wire in
// cleartext.
func TestNew_APICallRefusesARedirectFromHTTPSToHTTP(t *testing.T) {
	target := &elsewhere{}
	to := target.server(t)
	origin := redirectingAPI(t, http.StatusFound, to.URL, true)

	c := testClient(t, origin, WithTransport(origin.Client().Transport))
	if _, err := c.ListClusterTypesWithResponse(context.Background(), "us-texas-1", nil); err == nil {
		t.Fatal("the call succeeded, want the refused redirect as its error")
	}
	target.assertUntouched(t)
}

// The token belongs to the endpoint. A request the client's own doer sends
// anywhere else, by a redirect or otherwise, goes without it.
func TestNew_TokenStaysOnTheEndpointsHost(t *testing.T) {
	var seen atomic.Value
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen.Store(r.Header.Get("Authorization"))
	}))
	t.Cleanup(other.Close)
	origin := redirectingAPI(t, http.StatusFound, other.URL, false)

	doer := testClient(t, origin).ClientInterface.(*Client).Client
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, other.URL+"/anything", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := doer.Do(req)
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	_ = resp.Body.Close()
	if got, _ := seen.Load().(string); got != "" {
		t.Errorf("another host received Authorization %q", got)
	}
}

// The binding is on the scheme as well as the host. An https endpoint's token
// must not go to the same host and port over http, where the path can read it.
func TestNew_TokenStaysOffHTTPToTheEndpointsHost(t *testing.T) {
	seen := map[string]string{}
	rt := schemeRecorder(func(req *http.Request) *http.Response {
		if req.URL.Path == "/v1/regions/global/auth/token" {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"access_token":"token-1","token_type":"Bearer","expires_in":900}`)),
				Request:    req,
			}
		}
		seen[req.URL.Scheme] = req.Header.Get("Authorization")
		return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody, Request: req}
	})
	c, err := New("https://api.k0rdent.example:8443",
		WithCredential(NewServiceAccountCredential("sa-tf@vendor.iam", "k0r_secret", nil)),
		WithTransport(rt))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	doer := c.ClientInterface.(*Client).Client
	for _, scheme := range []string{"https", "http"} {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet,
			scheme+"://api.k0rdent.example:8443/v1/anything", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := doer.Do(req)
		if err != nil {
			t.Fatalf("send over %s: %v", scheme, err)
		}
		_ = resp.Body.Close()
	}
	if got := seen["https"]; got != "Bearer token-1" {
		t.Fatalf("https to the endpoint sent Authorization %q, want the token", got)
	}
	if got := seen["http"]; got != "" {
		t.Errorf("http to the endpoint's host and port sent Authorization %q", got)
	}
}

// schemeRecorder answers every request in process, so no request leaves it.
type schemeRecorder func(*http.Request) *http.Response

func (f schemeRecorder) RoundTrip(req *http.Request) (*http.Response, error) { return f(req), nil }
