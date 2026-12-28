package acceptance

import (
	"bytes"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tfprotov6"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

func TestPipelineTokenChecksPrivateData(t *testing.T) {
	const token = "synthetic-create-token-21"
	private, err := json.Marshal(map[string][]byte{"cluster_create": []byte(`{"token":"` + token + `"}`)})
	if err != nil {
		t.Fatal(err)
	}
	encoded := base64.StdEncoding.EncodeToString(private)
	found, err := pipelineStatePrivateToken(encoded, token)
	if err != nil {
		t.Fatal(err)
	}
	if !found {
		t.Error("base64 provider-private state token wasn't detected")
	}
	response := &tfprotov6.PlanResourceChangeResponse{PlannedPrivate: private}
	if plannedErr := testmatrix.PlannedPrivateToken(response, token); plannedErr == nil {
		t.Error("planned provider-private token wasn't rejected before apply")
	} else if bytes.Contains([]byte(plannedErr.Error()), []byte(token)) {
		t.Errorf("planned-private finding repeated the token: %v", err)
	}
	if os.Getenv("K0RDENT_TEST_PIPELINE_PRIVATE_STATE_FIXTURE") == "1" {
		dir := t.TempDir()
		stub := filepath.Join(dir, "terraform")
		if writeErr := os.WriteFile(stub, []byte("#!/bin/sh\nprintf '%s\\n' \"$PIPELINE_STATE_FIXTURE\"\n"), 0o700); writeErr != nil {
			t.Fatal(err)
		}
		state := fmt.Sprintf(`{"version":4,"resources":[{"mode":"managed","type":"k0rdent_kubernetes_cluster","name":"test","instances":[{"index_key":"fixture","status":"ready","attributes":{"uid":"fixture","state":"active"},"private":%q}]}]}`, base64.StdEncoding.EncodeToString(private))
		t.Setenv("PIPELINE_STATE_FIXTURE", state)
		p := &pipelineRun{cliRun: &cliRun{t: t, terraform: stub, dir: dir}, token: token}
		p.state()
		return
	}

	t.Parallel()
	cmd := exec.Command(os.Args[0], "-test.run=^TestPipelineTokenChecksPrivateData$")
	cmd.Env = append(quietEnviron(), "TF_ACC=", "K0RDENT_TEST_PIPELINE_PRIVATE_STATE_FIXTURE=1")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatal("the state reader accepted a synthetic provider-private token")
	}
	if !bytes.Contains(out, []byte("provider-private state")) {
		t.Fatalf("the state reader failed for the wrong reason: %v\n%s", err, out)
	}
}

func pipelineStatePrivateToken(encoded, token string) (bool, error) {
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return false, fmt.Errorf("decoding provider-private state: %w", err)
	}
	return pipelinePrivateToken(raw, token)
}

func pipelinePrivateToken(raw []byte, token string) (bool, error) {
	if token == "" || len(raw) == 0 {
		return false, nil
	}
	var private map[string][]byte
	if err := json.Unmarshal(raw, &private); err != nil {
		return false, fmt.Errorf("decoding provider-private values: %w", err)
	}
	for _, value := range private {
		if bytes.Contains(value, []byte(token)) {
			return true, nil
		}
	}
	return false, nil
}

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

// restore puts back the bytes savedBackendState returned.
func (b *pipelineStateBackend) restore(path, state string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.states[path] = []byte(state)
}

func (b *pipelineStateBackend) methodLog(path string) []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.methods[path])
}

// The CLI may read before taking the lock. Require a read inside it too.
func lockedStateAccess(methods []string) bool {
	var locked, read bool
	for _, method := range methods {
		switch method {
		case "LOCK":
			if locked {
				return false
			}
			locked, read = true, false
		case "UNLOCK":
			if !locked || !read {
				return false
			}
			locked = false
		case http.MethodGet:
			read = read || locked
		case http.MethodPost, http.MethodDelete:
			if !locked {
				return false
			}
		}
	}
	return read && !locked
}

func TestPipelineLockedStateAccess(t *testing.T) {
	t.Parallel()
	for methods, want := range map[string]bool{
		"GET LOCK GET POST UNLOCK": true,
		"LOCK GET UNLOCK":          true,
		"GET LOCK UNLOCK":          false,
		"LOCK GET":                 false,
		"LOCK GET UNLOCK POST":     false,
		"UNLOCK GET LOCK":          false,
	} {
		if got := lockedStateAccess(strings.Fields(methods)); got != want {
			t.Errorf("%s: locked = %t, want %t", methods, got, want)
		}
	}
}

func TestPipelineStateBackendRejectsUnsafeRequests(t *testing.T) {
	t.Parallel()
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
			b := newPipelineStateBackend(t)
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

func (b *pipelineStateBackend) methodCounts(path string) map[string]int {
	counts := map[string]int{}
	for _, method := range b.methodLog(path) {
		counts[method]++
	}
	return counts
}
