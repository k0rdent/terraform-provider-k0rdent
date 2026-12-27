package fakeserver

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestOwnerTreatsConnectionRefusalAsStopped(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "curl"), []byte("#!/bin/sh\nexit 7\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	status, err := owner("GET", "http://127.0.0.1:1/_harness/ready", "token")
	if err != nil || status != 0 {
		t.Fatalf("owner status = %d, error = %v, want a stopped fake", status, err)
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	if _, err := Ready("http://"+listener.Addr().String(), "token"); err == nil {
		t.Error("curl exit 7 reported a stopped fake while the direct listener was open")
	}
}

func TestReadyRejectsZeroWithoutADirectRefusal(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "curl"), []byte("#!/bin/sh\nprintf 000\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	if _, err := Ready("http://127.0.0.1:1", "token"); err == nil {
		t.Error("curl output 000 reported a stopped fake without a verified refusal")
	}
}

func TestOwnerUsesOnlyLoopbackHTTPWithCurlConfigDisabled(t *testing.T) {
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "curl-args")
	curl := filepath.Join(dir, "curl")
	stub := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$CURL_ARGS\"\nprintf '204'\n"
	if err := os.WriteFile(curl, []byte(stub), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("CURL_ARGS", argsFile)

	for _, rawURL := range []string{"https://127.0.0.1:8443", "http://192.0.2.1", "http://localhost:8080", "not a URL", "-o/tmp/x"} {
		t.Run("refuse "+rawURL, func(t *testing.T) {
			if err := os.Remove(argsFile); err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			status, err := owner("GET", rawURL, "token")
			if err == nil {
				t.Errorf("owner accepted %q", rawURL)
			}
			if status != 0 {
				t.Errorf("status = %d, want a refusal before curl", status)
			}
			if _, err := os.Stat(argsFile); !os.IsNotExist(err) {
				t.Errorf("curl ran for %q", rawURL)
			}
		})
	}

	for _, rawURL := range []string{"http://127.0.0.1:8080/_harness/ready", "http://[::1]:8080/_harness/ready"} {
		t.Run("allow "+rawURL, func(t *testing.T) {
			if err := os.Remove(argsFile); err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			if status, err := owner("GET", rawURL, "token"); err != nil || status != 204 {
				t.Fatalf("status = %d, error = %v, want 204", status, err)
			}
			raw, err := os.ReadFile(argsFile)
			if err != nil {
				t.Fatal(err)
			}
			args := strings.Fields(string(raw))
			if len(args) == 0 || args[0] != "--disable" {
				t.Fatalf("curl args = %q, want --disable first", args)
			}
			foundURL, foundDirect := false, false
			for i, arg := range args[:len(args)-1] {
				foundURL = foundURL || arg == "--url" && args[i+1] == rawURL
				foundDirect = foundDirect || arg == "--noproxy" && args[i+1] == "*"
			}
			if !foundURL {
				t.Errorf("curl args = %q, want --url %q", args, rawURL)
			}
			if !foundDirect {
				t.Error("curl did not explicitly disable proxy routing")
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
