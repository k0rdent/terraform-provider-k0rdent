package acceptance

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

type pipelineStateBackend struct {
	server   *httptest.Server
	password string
	mu       sync.Mutex
	states   map[string][]byte
	locks    map[string][]byte
	methods  map[string][]string
}

func newPipelineStateBackend(t *testing.T) *pipelineStateBackend {
	t.Helper()
	b := &pipelineStateBackend{
		password: pipelineRandomHex(t, 32),
		states:   map[string][]byte{},
		locks:    map[string][]byte{},
		methods:  map[string][]string{},
	}
	b.server = httptest.NewServer(http.HandlerFunc(b.serveHTTP))
	t.Cleanup(b.server.Close)
	return b
}

func pipelineRandomHex(t *testing.T, size int) string {
	t.Helper()
	buf := make([]byte, size)
	if _, err := rand.Read(buf); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(buf)
}

func (b *pipelineStateBackend) attach(c *cliRun, path string) {
	c.t.Helper()
	address := b.server.URL + path
	for name, value := range map[string]string{
		"TF_HTTP_USERNAME":       "terraform",
		"TF_HTTP_PASSWORD":       b.password,
		"TF_HTTP_ADDRESS":        address,
		"TF_HTTP_LOCK_ADDRESS":   address,
		"TF_HTTP_UNLOCK_ADDRESS": address,
	} {
		c.addEnv(name, value)
	}
}

func (b *pipelineStateBackend) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if !b.loopbackHost(r.Host) {
		http.Error(w, "this backend serves only its own loopback address", http.StatusForbidden)
		return
	}
	if r.Header.Get("Origin") != "" || r.Header.Get("Sec-Fetch-Mode") != "" || r.Header.Get("Sec-Fetch-Site") != "" {
		http.Error(w, "this backend doesn't serve browsers", http.StatusForbidden)
		return
	}
	if _, password, ok := r.BasicAuth(); !ok || subtle.ConstantTimeCompare([]byte(password), []byte(b.password)) != 1 {
		w.Header().Set("WWW-Authenticate", `Basic realm="pipeline-state"`)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	path := r.URL.Path
	b.methods[path] = append(b.methods[path], r.Method)
	switch r.Method {
	case http.MethodGet:
		body, ok := b.states[path]
		if !ok {
			http.Error(w, "no state", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if _, err := w.Write(body); err != nil {
			return
		}
	case http.MethodPost:
		b.saveState(w, r, path)
	case http.MethodDelete:
		delete(b.states, path)
		w.WriteHeader(http.StatusOK)
	case "LOCK":
		b.lock(w, r, path)
	case "UNLOCK":
		delete(b.locks, path)
		w.WriteHeader(http.StatusOK)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (b *pipelineStateBackend) loopbackHost(host string) bool {
	_, port, err := net.SplitHostPort(b.server.Listener.Addr().String())
	if err != nil {
		return false
	}
	for _, name := range []string{"127.0.0.1", "localhost", "::1"} {
		if strings.EqualFold(host, net.JoinHostPort(name, port)) {
			return true
		}
	}
	return false
}

func (b *pipelineStateBackend) saveState(w http.ResponseWriter, r *http.Request, path string) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if !json.Valid(body) {
		http.Error(w, "state isn't JSON", http.StatusBadRequest)
		return
	}
	b.states[path] = body
	w.WriteHeader(http.StatusOK)
}

func (b *pipelineStateBackend) lock(w http.ResponseWriter, r *http.Request, path string) {
	if held, ok := b.locks[path]; ok {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusLocked)
		if _, err := w.Write(held); err != nil {
			return
		}
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	b.locks[path] = body
	w.WriteHeader(http.StatusOK)
}

// savedBackendState compares the bytes stored by the backend without a CLI
// refresh or a state write in the comparison itself.
func (p *pipelineRun) savedBackendState() string {
	p.t.Helper()
	status, body := p.backend.requestPath(p.t, http.MethodGet, "/"+p.name, "", p.backend.password)
	if status != http.StatusOK || !json.Valid([]byte(body)) {
		p.t.Fatalf("HTTP backend state read answered %d, want 200 with valid JSON", status)
	}
	if strings.Contains(body, p.token) {
		p.t.Fatal("the create token reached the HTTP backend state")
	}
	return body
}

func (b *pipelineStateBackend) methodCounts(path string) map[string]int {
	b.mu.Lock()
	defer b.mu.Unlock()
	counts := map[string]int{}
	for _, method := range b.methods[path] {
		counts[method]++
	}
	return counts
}

func TestPipelineStateBackendRejectsUnsafeRequests(t *testing.T) {
	t.Parallel()
	b := newPipelineStateBackend(t)
	for _, tc := range []struct {
		name     string
		password string
		host     string
		header   string
		want     int
	}{
		{name: "wrong password", password: "wrong", want: http.StatusUnauthorized},
		{name: "wrong host", host: "example.invalid", want: http.StatusForbidden},
		{name: "origin", header: "Origin", want: http.StatusForbidden},
		{name: "fetch mode", header: "Sec-Fetch-Mode", want: http.StatusForbidden},
		{name: "fetch site", header: "Sec-Fetch-Site", want: http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req, err := http.NewRequest(http.MethodGet, b.server.URL+"/state", nil)
			if err != nil {
				t.Fatal(err)
			}
			password := b.password
			if tc.password != "" {
				password = tc.password
			}
			req.SetBasicAuth("terraform", password)
			if tc.host != "" {
				req.Host = tc.host
			}
			if tc.header != "" {
				req.Header.Set(tc.header, "https://example.invalid")
			}
			resp, err := b.server.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != tc.want {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tc.want)
			}
			if tc.want == http.StatusUnauthorized && resp.Header.Get("WWW-Authenticate") == "" {
				t.Fatal("the authentication challenge is missing")
			}
		})
	}
}

func TestPipelineStateBackendReturnsTheHeldLock(t *testing.T) {
	t.Parallel()
	b := newPipelineStateBackend(t)
	first := `{"ID":"first"}`
	second := `{"ID":"second"}`
	if status, _ := b.request(t, "LOCK", first, b.password); status != http.StatusOK {
		t.Fatalf("first LOCK status = %d", status)
	}
	status, body := b.request(t, "LOCK", second, b.password)
	if status != http.StatusLocked || body != first {
		t.Fatalf("second LOCK = %d %s, want %d with the first holder", status, body, http.StatusLocked)
	}
	if status, _ := b.request(t, "UNLOCK", first, b.password); status != http.StatusOK {
		t.Fatalf("UNLOCK status = %d", status)
	}
	if status, _ := b.request(t, "LOCK", second, b.password); status != http.StatusOK {
		t.Fatalf("LOCK after UNLOCK status = %d", status)
	}
}

func (b *pipelineStateBackend) request(t *testing.T, method, body, password string) (int, string) {
	t.Helper()
	return b.requestPath(t, method, "/state", body, password)
}

func (b *pipelineStateBackend) requestPath(t *testing.T, method, path, body, password string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, b.server.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.SetBasicAuth("terraform", password)
	resp, err := b.server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(raw)
}
