package provider

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

const loopbackProxyHelper = "K0RDENT_PROVIDER_LOOPBACK_PROXY_HELPER"

// Every endpoint spelling the cleartext check accepts as loopback stays off
// HTTP_PROXY: the token request carries the API key, the read carries the
// bearer token and the kubeconfig download carries cluster credentials. Go
// reads the proxy environment once per process, so each spelling runs in a
// fresh one.
func TestALoopbackEndpointNeverGoesThroughTheProxy(t *testing.T) {
	if os.Getenv(loopbackProxyHelper) == "1" {
		checkPlatformProxySelection(t)
		loopbackProxyHelperRun(t)
		return
	}

	rig := &loopbackProxyRig{proxied: new(loopbackRecorder), reached: new(loopbackRecorder)}
	proxyAPI := loopbackAPI(t, new(loopbackRecorder))
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rig.proxied.add(r.Method + " " + r.URL.Path)
		proxyAPI.ServeHTTP(w, r)
	}))
	t.Cleanup(proxy.Close)
	rig.proxyURL = proxy.URL
	origin := httptest.NewServer(loopbackAPI(t, rig.reached))
	t.Cleanup(origin.Close)
	port := origin.URL[strings.LastIndex(origin.URL, ":")+1:]

	for _, tc := range []struct{ endpoint, noProxy string }{
		{"http://localhost.:" + port, "localhost,127.0.0.1"},
		{"http://LocalHost:" + port, ""},
	} {
		t.Run(tc.endpoint, func(t *testing.T) { rig.check(t, tc.endpoint, tc.noProxy) })
	}
}

// loopbackProxyRig is the proxy every spelling sets as HTTP_PROXY and what it
// and the loopback endpoint received.
type loopbackProxyRig struct {
	proxyURL         string
	proxied, reached *loopbackRecorder
}

// check runs the helper process against endpoint with HTTP_PROXY set and
// NO_PROXY as given, and requires every request to reach the endpoint itself.
func (rig *loopbackProxyRig) check(t *testing.T, endpoint, noProxy string) {
	if !endpointIsLoopback(endpoint) {
		t.Fatalf("the cleartext check doesn't treat %s as loopback", endpoint)
	}
	rig.proxied.reset()
	rig.reached.reset()
	cmd := exec.Command(os.Args[0], "-test.run=^TestALoopbackEndpointNeverGoesThroughTheProxy$")
	cmd.Env = append(withoutProxyEnv(os.Environ()),
		loopbackProxyHelper+"=1",
		"K0RDENT_LOOPBACK_ENDPOINT="+endpoint,
		"HTTP_PROXY="+rig.proxyURL, "http_proxy="+rig.proxyURL,
		"NO_PROXY="+noProxy, "no_proxy="+noProxy)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("the loopback requests failed: %v\n%s", err, out)
	}
	if got := rig.proxied.all(); len(got) > 0 {
		t.Errorf("the proxy received %d request(s), want none:\n  %s", len(got), strings.Join(got, "\n  "))
	}
	want := []string{"POST /v1/regions/global/auth/token", "GET /v1/regions/us-texas-1/compute/cluster-types",
		"GET /v1/regions/us-texas-1/projects/demo/compute/clusters/example/kubeconfig"}
	if got := rig.reached.all(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("the endpoint received:\n  %s\nwant:\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

func checkPlatformProxySelection(t *testing.T) {
	t.Helper()
	transport := NewPlatformTransport()
	for _, tc := range []struct{ host, proxy string }{
		{"localhost.", ""},
		{"LocalHost", ""},
		{"127.0.0.2", ""},
		{"[::1]", ""},
		{"api.k0rdent.example", os.Getenv("HTTP_PROXY")},
	} {
		req, err := http.NewRequest(http.MethodGet, "http://"+tc.host+":8080", nil)
		if err != nil {
			t.Fatal(err)
		}
		proxy, err := transport.Proxy(req)
		got := ""
		if proxy != nil {
			got = proxy.String()
		}
		if err != nil || got != tc.proxy {
			t.Errorf("platform proxy for %s = %q (%v), want %q", tc.host, got, err, tc.proxy)
		}
	}
}

func loopbackProxyHelperRun(t *testing.T) {
	// Resolve both localhost spellings without depending on the host resolver.
	pool := testTransport(t)
	dial := pool.DialContext
	pool.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		if host, port, err := net.SplitHostPort(address); err == nil && strings.EqualFold(strings.TrimSuffix(host, "."), "localhost") {
			address = net.JoinHostPort("127.0.0.1", port)
		}
		return dial(ctx, network, address)
	}
	endpoint := os.Getenv("K0RDENT_LOOPBACK_ENDPOINT")
	credential := CredentialSource{Kind: APIKeyCredential, APIKey: "dummy-api-key"}
	client, err := k0rdent.New(endpoint, k0rdent.WithCredential(credential.build()), k0rdent.WithTransport(pool))
	if err != nil {
		t.Fatal(err)
	}
	read, err := client.ListClusterTypesWithResponse(t.Context(), "us-texas-1", nil)
	if err != nil || read.StatusCode() != http.StatusOK {
		t.Fatalf("read: %v", err)
	}
	download, err := client.GetClusterKubeconfig(t.Context(), "us-texas-1", "demo", "example")
	if err != nil {
		t.Fatalf("kubeconfig download: %v", err)
	}
	_ = download.Body.Close()

	// A kubeconfig that names no proxy-url falls back to the environment.
	relay, err := relayUpstreamTransport(kubeconfigConnection{})
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		t.Fatal(err)
	}
	if proxy, err := relay.Proxy(req); err != nil || proxy != nil {
		t.Fatalf("the kubeconfig relay sends %s through proxy %v (%v), want none", endpoint, proxy, err)
	}
}

func loopbackAPI(t *testing.T, reached *loopbackRecorder) http.Handler {
	write := func(w http.ResponseWriter, body string) {
		if _, err := io.WriteString(w, body); err != nil {
			t.Errorf("write: %v", err)
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/regions/global/auth/token", func(w http.ResponseWriter, r *http.Request) {
		reached.add(r.Method + " " + r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		write(w, `{"access_token":"synthetic-bearer","token_type":"Bearer","expires_in":900}`)
	})
	mux.HandleFunc("GET /v1/regions/{region}/compute/cluster-types", func(w http.ResponseWriter, r *http.Request) {
		reached.add(r.Method + " " + r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		write(w, `{"clusterTypes":[]}`)
	})
	mux.HandleFunc("GET /v1/regions/{region}/projects/{project}/compute/clusters/{id}/kubeconfig", func(w http.ResponseWriter, r *http.Request) {
		reached.add(r.Method + " " + r.URL.Path)
		w.Header().Set("Content-Type", "application/yaml")
		write(w, "apiVersion: v1\nkind: Config\n")
	})
	return mux
}

func withoutProxyEnv(env []string) []string {
	kept := env[:0:0]
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		switch strings.ToUpper(name) {
		case "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "ALL_PROXY", "REQUEST_METHOD":
			continue
		}
		kept = append(kept, kv)
	}
	return kept
}

type loopbackRecorder struct {
	mu    sync.Mutex
	calls []string
}

func (r *loopbackRecorder) add(call string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, call)
}

func (r *loopbackRecorder) all() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.calls...)
}

func (r *loopbackRecorder) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = nil
}
