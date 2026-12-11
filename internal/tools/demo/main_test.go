package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/apiaudit"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/cliout"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/quiet"
)

// demoBinary builds this command once per test.
func demoBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "demo")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	return bin
}

// runDemo runs the demo in mode with the run directory dir, stdin as its
// input, and returns everything it printed and whether it succeeded.
func runDemo(t *testing.T, bin, dir, stdin string, mode ...string) (string, bool) {
	t.Helper()
	return runDemoEnv(t, bin, dir, stdin, nil, mode...)
}

func runDemoEnv(t *testing.T, bin, dir, stdin string, env []string, mode ...string) (string, bool) {
	t.Helper()
	cmd := exec.Command(bin, mode...)
	cmd.Dir = "."
	cmd.Env = append(append(os.Environ(), "DEMO_RUN_DIR="+dir, "TF_BIN=terraform"), env...)
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.CombinedOutput()
	return string(out), err == nil
}

// The fake's owner token goes in a header, the readiness check and the
// shutdown are the harness's own requests, and stopping waits until the fake
// stops answering.
func TestStopFakeUsesTheOwnerToken(t *testing.T) {
	t.Parallel()
	t.Run("acknowledged shutdown", func(t *testing.T) { checkOwnedFakeShutdown(t, false) })
	t.Run("listener closes before acknowledging shutdown", func(t *testing.T) { checkOwnedFakeShutdown(t, true) })
}

func checkOwnedFakeShutdown(t *testing.T, closesFirst bool) {
	t.Helper()
	const token = "dummy-owner-token-not-a-secret"
	var mu sync.Mutex
	var calls []string
	var self atomic.Pointer[httptest.Server]
	stopped := make(chan error, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls = append(calls, r.Method+" "+r.URL.Path)
		mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer "+token || r.Header.Get("User-Agent") != apiaudit.HarnessUserAgent {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/_harness/ready":
			w.WriteHeader(http.StatusNoContent)
		case "/_harness/shutdown":
			if closesFirst {
				stopped <- self.Load().Config.Close()
				return
			}
			w.WriteHeader(http.StatusAccepted)
			// Stopped after this answer, as the fake's Shutdown stops it.
			go func() { stopped <- self.Load().Config.Shutdown(context.Background()) }()
		}
	}))
	self.Store(srv)
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	d := &demo{runDir: dir, portFile: filepath.Join(dir, "endpoint"), secretsFile: filepath.Join(dir, "fake-secrets.env")}
	stdout, stderr := &strings.Builder{}, &strings.Builder{}
	d.stdout, d.stderr, d.out, d.errOut = stdout, stderr, cliout.New(stdout), cliout.New(stderr)
	if err := os.WriteFile(d.portFile, []byte(srv.URL+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	secrets := "FAKE_OWNER_TOKEN='" + token + "'\n"
	for _, name := range []string{"FAKE_CLIENT_ID", "FAKE_CLIENT_SECRET", "FAKE_PROJECT_CLIENT_ID", "FAKE_PROJECT_CLIENT_SECRET"} {
		secrets += name + "='x'\n"
	}
	if err := os.WriteFile(d.secretsFile, []byte(secrets), 0o600); err != nil {
		t.Fatal(err)
	}
	if !d.fakeRunning() {
		t.Fatal("a fake answering its owner token wasn't taken as running")
	}
	if err := d.stopFake(); err != nil {
		t.Fatalf("stopFake: %v\n%s", err, d.stdout)
	}
	if err := <-stopped; err != nil {
		t.Fatalf("the stand-in fake's shutdown: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(strings.Join(calls, "\n"), "POST /_harness/shutdown") {
		t.Fatalf("the demo never asked its fake to shut down: %q", calls)
	}
	if _, err := os.Stat(d.secretsFile); err == nil {
		t.Fatal("the stopped fake's secrets file was left behind")
	}
}

// cleanup and env read the run directory's secrets file, so a planted run
// directory is refused before it's read, and a cleanup with no run directory
// has nothing to stop and makes none.
func TestRunDirectoryGuards(t *testing.T) {
	t.Parallel()
	bin := demoBinary(t)
	work := t.TempDir()
	checkSymlinkRunDirectory(t, bin, work)
	file := filepath.Join(work, "a-file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, ok := runDemo(t, bin, file, "", "cleanup"); ok || !strings.Contains(out, "could not create") {
		t.Errorf("cleanup used a file as its run directory: %v\n%s", ok, out)
	}

	missing := filepath.Join(work, "no-demo", "run")
	if out, ok := runDemo(t, bin, missing, "", "cleanup"); !ok || !strings.Contains(out, "no owned fake was running") {
		t.Errorf("cleanup failed with no run directory: %v\n%s", ok, out)
	}
	if _, err := os.Stat(filepath.Join(work, "no-demo")); err == nil {
		t.Error("cleanup made the run directory it was asked to clean up")
	}
	if out, ok := runDemo(t, bin, missing, "", "bogus"); ok || !strings.Contains(out, "unknown command bogus") {
		t.Errorf("an unknown mode was accepted: %v\n%s", ok, out)
	}
}

// Each mode against a real fake: up starts it and builds the provider, env
// prints what a new shell needs, a second up reuses the fake, down stops it,
// and session keeps it for as long as its shell runs. make demo runs the
// whole sequence.
func TestDemoModes(t *testing.T) {
	bin := demoBinary(t)
	dir := filepath.Join(t.TempDir(), "run")
	t.Cleanup(func() { _, _ = runDemo(t, bin, dir, "", "down") })

	out, ok := runDemo(t, bin, dir, "", "up")
	if !ok || !strings.Contains(out, "The fake is running and the provider is built.") || !strings.Contains(out, "make demo-down") {
		t.Fatalf("up: %v\n%s", ok, out)
	}
	info, err := os.Stat(dir)
	if err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("the run directory isn't private: %v %v", info, err)
	}
	for _, f := range []string{"terraform.rc", "terraform/main.tf", "endpoint", "fake-secrets.env"} {
		if _, err = os.Stat(filepath.Join(dir, f)); err != nil {
			t.Fatalf("up left no %s: %v", f, err)
		}
	}
	checkDemoEnvironment(t, bin, dir)
	if out, ok = runDemo(t, bin, dir, "", "up"); !ok || !strings.Contains(out, "reusing the fake already listening") {
		t.Fatalf("a second up didn't reuse the fake: %v\n%s", ok, out)
	}
	if out, ok = runDemo(t, bin, dir, "", "down"); !ok || !strings.Contains(out, "stopped the owned fake control plane") {
		t.Fatalf("down: %v\n%s", ok, out)
	}
	if out, ok = runDemo(t, bin, dir, "", "env"); ok || !strings.Contains(out, "no fake is ready for this run directory") {
		t.Fatalf("env after down: %v\n%s", ok, out)
	}

	checkFailedDemoCleanup(t, bin, dir)

	checkManagedDemoSession(t, bin, dir)
}

func TestDemoStopsBeforeReconcilingAReplacement(t *testing.T) {
	bin := demoBinary(t)
	temp := t.TempDir()
	cli := filepath.Join(temp, "terraform")
	if err := os.WriteFile(cli, []byte(`#!/bin/sh
printf '%s\n' "$1" >> "$DEMO_TEST_CALLS"
case "$1" in
version) echo "Terraform v1.15.5";;
import) touch "$DEMO_TEST_IMPORT";;
plan)
  if test -f "$DEMO_TEST_IMPORT"; then
    echo "# demo must be replaced"
    exit 2
  fi
  ;;
esac
`), 0o700); err != nil {
		t.Fatal(err)
	}
	calls := filepath.Join(temp, "calls")
	out, ok := runDemoEnv(t, bin, filepath.Join(temp, "run"), "", []string{
		"TF_BIN=" + cli, "DEMO_KEEP=0", "DEMO_TEST_IMPORT=" + filepath.Join(temp, "imported"), "DEMO_TEST_CALLS=" + calls,
	}, "run")
	if ok || !strings.Contains(out, "the plan after import proposes REPLACING a running resource") ||
		!strings.Contains(out, "stopped the owned fake control plane") {
		t.Fatalf("a replacement wasn't refused and cleaned up: %v\n%s", ok, out)
	}
	transcript, err := os.ReadFile(calls) //nolint:gosec // the test's own stub recorded it
	if err != nil {
		t.Fatal(err)
	}
	_, afterImport, imported := strings.Cut(string(transcript), "\nimport\n")
	if !imported || afterImport != "plan\n" {
		t.Errorf("the demo ran more than a plan after import: %q", transcript)
	}
}

func checkSymlinkRunDirectory(t *testing.T, bin, work string) {
	t.Helper()
	target := filepath.Join(work, "planted-target")
	if err := os.MkdirAll(target, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"endpoint": "http://127.0.0.1:1\n", "fake-secrets.env": "FAKE_OWNER_TOKEN=x\n"} {
		if err := os.WriteFile(filepath.Join(target, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	planted := filepath.Join(work, "planted")
	if err := os.Symlink(target, planted); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"cleanup", "env", "up", "session", "run"} {
		out, ok := runDemoEnv(t, bin, planted, "", []string{"TF_BIN=false"}, mode)
		if ok || !strings.Contains(out, "is a symlink") {
			t.Errorf("%s used a planted run directory: %v\n%s", mode, ok, out)
		}
		for _, name := range []string{"endpoint", "fake-secrets.env"} {
			if _, err := os.Stat(filepath.Join(target, name)); err != nil {
				t.Errorf("%s cleanup touched the planted %s: %v", mode, name, err)
			}
		}
	}
}

func checkDemoEnvironment(t *testing.T, bin, dir string) {
	t.Helper()
	out, ok := runDemo(t, bin, dir, "", "env")
	// Pasted whole into interactive zsh, which runs a # line as a command.
	if strings.Contains(out, "\n#") || strings.HasPrefix(out, "#") {
		t.Fatalf("env prints a comment line\n%s", out)
	}
	for _, want := range []string{"export DEMO_RUN_DIR=", "export K0RDENT_CLIENT_ID='", "export K0RDENT_CLIENT_SECRET='k0r_fake_secret_", "export TF_VAR_endpoint='http://127.0.0.1:", "terraform plan -var endpoint="} {
		if !ok || !strings.Contains(out, want) {
			t.Fatalf("env doesn't print %q: %v\n%s", want, ok, out)
		}
	}
}

func checkFailedDemoCleanup(t *testing.T, bin, dir string) {
	t.Helper()
	// A run that fails stops the fake it started: an up whose Terraform
	// directory can't be made, and a full run whose CLI fails.
	blocked := filepath.Join(t.TempDir(), "a-file")
	if err := os.WriteFile(blocked, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		mode string
		env  []string
	}{{"up", []string{"DEMO_TF_DIR=" + filepath.Join(blocked, "terraform")}}, {"run", []string{"TF_BIN=false"}}} {
		if out, ok := runDemoEnv(t, bin, dir, "", c.env, c.mode); ok || !strings.Contains(out, "stopped the owned fake control plane") {
			t.Fatalf("a failed %s didn't stop its fake: %v\n%s", c.mode, ok, out)
		}
		if ps, _ := quiet.Run(nil, "", "ps", "-eo", "command"); strings.Contains(ps, filepath.Join(dir, "fakeapi")) {
			t.Fatalf("a failed %s left its fake running:\n%s", c.mode, ps)
		}
	}

}

func checkManagedDemoSession(t *testing.T, bin, dir string) {
	t.Helper()
	// The module cache is this machine's, so the session downloads nothing
	// and leaves nothing read-only behind. GOCACHE is left to the session,
	// which keeps its own under the run directory.
	modcache, err := exec.Command("go", "env", "GOMODCACHE").Output()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOMODCACHE", strings.TrimSpace(string(modcache)))
	t.Setenv("GOCACHE", "")
	out, ok := runDemo(t, bin, dir, "echo \"in-session $GOCACHE${TF_CLI_CONFIG_FILE:+ rc}${K0RDENT_CLIENT_SECRET:+ secret}\"\nexit\n", "session")
	if !ok || !strings.Contains(out, "Managed demo session ready at http://127.0.0.1:") ||
		!strings.Contains(out, "in-session "+filepath.Join(dir, "go-build")+" rc secret") || !strings.Contains(out, "stopped the owned fake control plane") {
		t.Fatalf("session: %v\n%s", ok, out)
	}
}
