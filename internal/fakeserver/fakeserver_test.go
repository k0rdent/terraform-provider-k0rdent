package fakeserver

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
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

type blockingStderr struct {
	mu      sync.Mutex
	text    string
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (w *blockingStderr) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.started) })
	<-w.release
	w.mu.Lock()
	defer w.mu.Unlock()
	w.text += string(p)
	return len(p), nil
}

func (w *blockingStderr) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.text
}

func TestKillClosesParentStdinAndStderr(t *testing.T) {
	var script strings.Builder
	for _, name := range secretNames {
		script.WriteString("echo " + name + "=stub >> \"$4\"\n")
	}
	script.WriteString("echo http://127.0.0.1:12345\necho 'test message' >&2\nread -r line\n")
	o := stubFake(t, script.String())
	stderr := &blockingStderr{started: make(chan struct{}), release: make(chan struct{})}
	o.Log = stderr
	fake, err := start(o, startupTimeout, func(context.Context, string) bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-stderr.started:
	case <-time.After(10 * time.Second):
		close(stderr.release)
		t.Fatalf("the fake did not write stderr (kill: %v)", fake.Kill())
	}

	killed := make(chan error, 1)
	go func() { killed <- fake.Kill() }()
	var killErr error
	returnedEarly := false
	select {
	case killErr = <-killed:
		returnedEarly = true
		t.Errorf("Kill returned before stderr copying finished: %v", killErr)
	case <-time.After(50 * time.Millisecond):
	}
	close(stderr.release)
	if !returnedEarly {
		select {
		case killErr = <-killed:
		case <-time.After(10 * time.Second):
			t.Fatal("Kill did not return after stderr copying finished")
		}
	}
	if killErr != nil {
		t.Errorf("Kill returned %v, want the expected killed exit ignored", killErr)
	}
	stdinFile, ok := fake.stdin.(*os.File)
	if !ok {
		t.Fatalf("parent stdin has type %T, want *os.File", fake.stdin)
	}
	_, statErr := stdinFile.Stat()
	if !errors.Is(statErr, os.ErrClosed) {
		t.Errorf("parent stdin Stat returned %v, want os.ErrClosed", statErr)
	}
	if got := stderr.String(); got != "test message\n" {
		t.Errorf("stderr = %q, want the completed test message", got)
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

// An owned fake ends when the process that started it does, however that
// process ends. Closing its stdin is what the end of this process does, so a
// fake that outlives it can't be left behind by a killed or timed-out run.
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
	if err := fake.stdin.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-fake.done:
		if fake.waitErr != nil {
			t.Fatal(fake.waitErr)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("the fake kept running after its caller's end of stdin closed (kill: %v)", fake.cmd.Process.Kill())
	}
}

func stubFake(t *testing.T, script string) Options {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "fake")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"+script), 0o700); err != nil {
		t.Fatal(err)
	}
	return Options{Bin: Binary{path: bin}, SecretsFile: filepath.Join(dir, "secrets"), URLFile: filepath.Join(dir, "url"), Owned: true}
}

func TestStartReportsEarlyExit(t *testing.T) {
	o := stubFake(t, "echo 'first line' >&2\nprintf '%8192s' x >&2\necho 'failed to listen' >&2\nexit 23\n")
	// Close the executable fixture before parallel tests can fork.
	t.Parallel()
	var log strings.Builder
	o.Log = &log
	fake, err := Start(o)
	if err == nil {
		t.Fatalf("Start succeeded after the fake exited (kill: %v)", fake.Kill())
	}
	if !strings.Contains(err.Error(), "exit status 23") || !strings.Contains(err.Error(), "failed to listen") {
		t.Errorf("missing exit status or log tail in %v", err)
	}
	if strings.Contains(err.Error(), "first line") || !strings.HasPrefix(log.String(), "first line") {
		t.Error("expected the full log in the writer and only its tail in the error")
	}
}

func TestStartWaitsPastTenSecondsForURL(t *testing.T) {
	var script strings.Builder
	for _, name := range secretNames {
		script.WriteString("echo " + name + "=stub >> \"$4\"\n")
	}
	script.WriteString("sleep 11\necho http://127.0.0.1:12345\nread -r line\n")
	o := stubFake(t, script.String())
	// Close the executable fixture before parallel tests can fork.
	t.Parallel()
	fake, err := start(o, startupTimeout, func(_ context.Context, host string) bool {
		return host == "127.0.0.1:12345"
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := fake.Kill(); err != nil {
		t.Error(err)
	}
	if fake.URL != "http://127.0.0.1:12345" {
		t.Errorf("got URL %q", fake.URL)
	}
}

func TestStartReportsDetachedExit(t *testing.T) {
	o := stubFake(t, "echo 'startup failed' >&2\nexit 1\n")
	// Close the executable fixture before parallel tests can fork.
	t.Parallel()
	log, err := os.OpenFile(filepath.Join(t.TempDir(), "fake.log"), os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = log.Close() }()
	o.Log = log
	o.Detach = true
	if _, err := Start(o); err == nil || !strings.Contains(err.Error(), "startup failed") {
		t.Fatalf("expected the detached fake's log in the error, got %v", err)
	}
}

func TestStartReportsLiveTimeout(t *testing.T) {
	o := stubFake(t, "read -r line\n")
	// Close the executable fixture before parallel tests can fork.
	t.Parallel()
	_, err := start(o, 100*time.Millisecond, probeTCP)
	if err == nil || !strings.Contains(err.Error(), "100ms") || !strings.Contains(err.Error(), "still running") {
		t.Fatalf("expected the wait and the live process in the error, got %v", err)
	}
}

func TestStartRejectsMissingBuiltBinary(t *testing.T) {
	t.Parallel()
	if _, err := Start(Options{}); err == nil {
		t.Fatal("started the fake without a build result")
	}
}
