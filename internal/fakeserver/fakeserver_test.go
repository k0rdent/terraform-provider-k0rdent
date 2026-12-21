package fakeserver

import (
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/apiaudit"
)

func TestOwnerTreatsConnectionRefusalAsStopped(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	if status, err := Ready(server.URL, "token"); err != nil || status != http.StatusNoContent {
		t.Fatalf("ready status = %d, error = %v", status, err)
	}
	server.Close()
	if status, err := Ready(server.URL, "token"); err != nil || status != 0 {
		t.Fatalf("ready status = %d, error = %v, want a stopped fake", status, err)
	}
}

func TestEmptyReplyIsProvisionalOnlyForShutdown(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_ = conn.Close()
	}))
	defer server.Close()
	if _, err := Ready(server.URL, "token"); err == nil {
		t.Error("empty ready reply reported a stopped fake with the listener open")
	}
	if status, err := Shutdown(server.URL, "token"); err != nil || status != 0 {
		t.Fatalf("empty shutdown reply returned %d, %v, want a provisional shutdown", status, err)
	}
}

func TestOwnerUsesOnlyLoopbackHTTP(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("NO_PROXY", "")
	for _, rawURL := range []string{"https://127.0.0.1:8443", "http://192.0.2.1", "http://localhost:8080", "not a URL", "-o/tmp/x"} {
		if status, err := owner(http.MethodGet, rawURL, "token"); err == nil || status != 0 {
			t.Errorf("owner accepted %q: %d, %v", rawURL, status, err)
		}
	}

	for _, address := range []string{"127.0.0.1:0", "[::1]:0"} {
		t.Run(address, func(t *testing.T) {
			listener, err := net.Listen("tcp", address)
			if err != nil {
				t.Skipf("listen on %s: %v", address, err)
			}
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/redirect" {
					t.Error("client followed a redirect")
				}
				if r.URL.Path != "/_harness/ready" || r.Method != http.MethodGet ||
					r.Header.Get("Authorization") != "Bearer token" || r.UserAgent() != apiaudit.HarnessUserAgent {
					t.Errorf("unexpected owner request: %s %s, headers %v", r.Method, r.URL, r.Header)
				}
				http.Redirect(w, r, "/redirect", http.StatusFound)
			}))
			_ = server.Listener.Close()
			server.Listener = listener
			server.Start()
			defer server.Close()
			if status, err := Ready(server.URL, "token"); err != nil || status != http.StatusFound {
				t.Fatalf("status = %d, error = %v, want 302", status, err)
			}
		})
	}
}

func TestAnOwnedFakeEndsWithItsCaller(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	bin, err := Build(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	log, err := os.Create(filepath.Join(dir, "fake.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = log.Close() }()
	fake, err := Start(Options{Bin: bin, SecretsFile: filepath.Join(dir, "secrets"), URLFile: filepath.Join(dir, "url"), Log: log, Detach: true, Owned: true})
	if err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { _, err := fake.cmd.Process.Wait(); exited <- err }()
	if err := fake.stdin.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-exited:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("the fake kept running after its caller's end of stdin closed (kill: %v)", fake.cmd.Process.Kill())
	}
}
