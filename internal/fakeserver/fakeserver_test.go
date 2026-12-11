package fakeserver

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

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
			if status := owner("GET", rawURL, "token"); status != 0 {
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
			if status := owner("GET", rawURL, "token"); status != 204 {
				t.Fatalf("status = %d, want 204", status)
			}
			raw, err := os.ReadFile(argsFile)
			if err != nil {
				t.Fatal(err)
			}
			args := strings.Fields(string(raw))
			if len(args) == 0 || args[0] != "--disable" {
				t.Errorf("curl args = %q, want --disable first", args)
			}
			foundURL := false
			for i, arg := range args {
				if arg == "--url" && i+1 < len(args) && args[i+1] == rawURL {
					foundURL = true
				}
			}
			if !foundURL {
				t.Errorf("curl args = %q, want --url %q", args, rawURL)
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
