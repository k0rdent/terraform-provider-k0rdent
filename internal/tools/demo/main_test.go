package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/apiaudit"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/cliout"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/execpath"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/quiet"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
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
	out, status := runDemoStatus(t, bin, dir, stdin, env, mode...)
	return out, status == 0
}

func runDemoStatus(t *testing.T, bin, dir, stdin string, env []string, mode ...string) (string, int) {
	t.Helper()
	cmd := exec.Command(bin, mode...)
	cmd.Dir = "."
	cmd.Env = append(append(os.Environ(), "DEMO_RUN_DIR="+dir, "TF_BIN=terraform"), env...)
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.CombinedOutput()
	if err == nil {
		return string(out), 0
	}
	if exit, ok := err.(*exec.ExitError); ok {
		return string(out), exit.ExitCode()
	}
	return string(out), 1
}

// The fake's owner token goes in a header, the readiness check and the
// shutdown are the harness's own requests, and stopping waits until the fake
// stops answering.
func TestStopFakeUsesTheOwnerToken(t *testing.T) {
	t.Parallel()
	t.Run("acknowledged shutdown", func(t *testing.T) { checkOwnedFakeShutdown(t, false) })
	t.Run("listener closes before acknowledging shutdown", func(t *testing.T) { checkOwnedFakeShutdown(t, true) })
}

func TestStopFakePreservesRunFilesWhenProbeFails(t *testing.T) {
	dir := t.TempDir()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_ = conn.Close()
	}))
	defer server.Close()

	d := &demo{runDir: dir, portFile: filepath.Join(dir, "endpoint"), secretsFile: filepath.Join(dir, "fake-secrets.env")}
	var stdout strings.Builder
	d.out, d.errOut = cliout.New(&stdout), cliout.New(io.Discard)
	t.Setenv("TF_BIN", "false")
	if err := os.WriteFile(d.portFile, []byte(server.URL+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	secrets := "FAKE_OWNER_TOKEN='token'\n"
	for _, name := range []string{"FAKE_CLIENT_ID", "FAKE_CLIENT_SECRET", "FAKE_PROJECT_CLIENT_ID", "FAKE_PROJECT_CLIENT_SECRET"} {
		secrets += name + "='x'\n"
	}
	if err := os.WriteFile(d.secretsFile, []byte(secrets), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, action := range []struct {
		name string
		run  func() error
	}{
		{"cleanup", d.stopFake},
		{"startup", d.startFake},
		{"demo-env", d.printEnvOfRunning},
	} {
		t.Run(action.name, func(t *testing.T) {
			if err := action.run(); err == nil || !strings.Contains(err.Error(), "owner-token readiness check failed:") {
				t.Errorf("got %v, want the owner-token readiness probe error", err)
			}
			for _, path := range []string{d.portFile, d.secretsFile} {
				if _, err := os.Stat(path); err != nil {
					t.Errorf("run file %s wasn't preserved: %v", filepath.Base(path), err)
				}
			}
		})
	}
	if strings.Contains(stdout.String(), "already stopped") {
		t.Errorf("HTTP failure was reported as a stopped fake:\n%s", stdout.String())
	}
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
	if endpoint, err := d.readyEndpoint(); err != nil || endpoint != srv.URL {
		t.Fatalf("readiness = %q, %v, want %s", endpoint, err, srv.URL)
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

type failingWriter struct{ io.Writer }

func (w failingWriter) Write(p []byte) (int, error) {
	n, err := w.Writer.Write(p)
	if err != nil {
		return n, err
	}
	return n, os.ErrClosed
}

func TestDemoUpStopsFakeAfterOutputFailure(t *testing.T) {
	modcache, err := exec.Command("go", "env", "GOMODCACHE").Output()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOMODCACHE", strings.TrimSpace(string(modcache)))
	dir := filepath.Join(t.TempDir(), "run")
	t.Setenv("DEMO_RUN_DIR", dir)
	t.Setenv("TF_BIN", "false")
	t.Cleanup(func() { _ = run([]string{"down"}, io.Discard, io.Discard) })

	var output strings.Builder
	status := run([]string{"up"}, failingWriter{&output}, io.Discard)
	if status != 1 {
		t.Errorf("up exit = %d, want 1", status)
	}
	log, err := os.ReadFile(filepath.Join(dir, "fake.log"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(log), "/_harness/shutdown") {
		t.Errorf("up didn't request fake shutdown after the output error:\n%s", log)
	}
	for _, name := range []string{"endpoint", "fake-secrets.env"} {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Errorf("%s remains after the failed up: %v", name, err)
		}
	}
}

func TestDemoUpStopsFakeAfterBrokenStdoutPipe(t *testing.T) {
	bin := demoBinary(t)
	dir := filepath.Join(t.TempDir(), "run")
	t.Cleanup(func() { _, _ = runDemo(t, bin, dir, "", "down") })

	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Close() }()
	if closeErr := reader.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	var stderr strings.Builder
	cmd := exec.Command(bin, "up")
	cmd.Env = append(os.Environ(), "DEMO_RUN_DIR="+dir, "TF_BIN=false")
	cmd.Stdout, cmd.Stderr = writer, &stderr
	err = cmd.Run()
	if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 1 || !strings.Contains(stderr.String(), "broken pipe") {
		t.Errorf("up wait result = %v, want exit status 1 and a broken pipe diagnostic", err)
	}
	log, err := os.ReadFile(filepath.Join(dir, "fake.log"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(log), "/_harness/shutdown") {
		t.Error("up did not request fake shutdown after the broken pipe")
	}
	for _, name := range []string{"endpoint", "fake-secrets.env"} {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Errorf("%s remains after the failed up: %v", name, err)
		}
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
	transcript, err := os.ReadFile(calls)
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
		if ps, _ := quiet.Run(nil, "", exec.Command("ps", "-eo", "command")); strings.Contains(ps, filepath.Join(dir, "fakeapi")) {
			t.Fatalf("a failed %s left its fake running:\n%s", c.mode, ps)
		}
	}

}

func TestDemoRefusesExistingStateInUnownedDirectory(t *testing.T) {
	for _, name := range []string{"terraform.tfstate", "terraform.tfstate.backup", ".terraform.lock.hcl"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("DEMO_RUN_DIR", filepath.Join(root, "run"))
			t.Setenv("DEMO_TF_DIR", filepath.Join(root, "existing"))
			d, setupErr := newDemo(io.Discard, io.Discard)
			if setupErr != nil {
				t.Fatal(setupErr)
			}
			for _, dir := range []string{d.runDir, d.tfDir} {
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			path := filepath.Join(d.tfDir, name)
			const marker = "user file"
			if err := os.WriteFile(path, []byte(marker), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := d.skipInit(); err == nil || !strings.Contains(err.Error(), "preexisting Terraform state or lock file "+name) {
				t.Errorf("skipInit error = %v, want a refusal naming %s", err, name)
			}
			got, err := os.ReadFile(path)
			if err != nil || string(got) != marker {
				t.Errorf("%s = %q, %v, want unchanged %q", name, got, err, marker)
			}
		})
	}
}

func writeDemoCleanupFiles(t *testing.T, dir string, count int) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < count; i++ {
		name := filepath.Join(dir, fmt.Sprintf("%04d", i))
		if err := os.WriteFile(name, []byte("remove me"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func waitForDemoRemoval(t *testing.T, path string) {
	t.Helper()
	if !testwait.Within(t.Context(), 10*time.Second, 100*time.Microsecond, func(context.Context) bool {
		_, err := os.Stat(path)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return os.IsNotExist(err)
	}) {
		t.Fatalf("timed out waiting for %s to be removed", path)
	}
}

func TestDemoPreservesStateCreatedAfterUnownedDirectoryCheck(t *testing.T) {
	root := t.TempDir()
	runDir, tfDir := filepath.Join(root, "run"), filepath.Join(root, "outside")
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeDemoCleanupFiles(t, filepath.Join(tfDir, ".terraform"), 1000)
	t.Setenv("DEMO_RUN_DIR", runDir)
	t.Setenv("DEMO_TF_DIR", tfDir)
	d, err := newDemo(io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() { done <- d.skipInit() }()
	waitForDemoRemoval(t, filepath.Join(tfDir, ".terraform", "0000"))
	for _, name := range []string{"terraform.tfstate", "terraform.tfstate.backup"} {
		if err := os.WriteFile(filepath.Join(tfDir, name), []byte("keep me"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"terraform.tfstate", "terraform.tfstate.backup"} {
		got, err := os.ReadFile(filepath.Join(tfDir, name))
		if err != nil || string(got) != "keep me" {
			t.Errorf("%s created after the check = %q, %v, want it preserved", name, got, err)
		}
	}
}

func TestDemoCleanupDoesNotFollowTerraformDirectorySwap(t *testing.T) {
	root := t.TempDir()
	runDir, tfDir := filepath.Join(root, "run"), filepath.Join(root, "run", "terraform")
	replacement := filepath.Join(root, "replacement")
	for _, dir := range []string{tfDir, replacement} {
		writeDemoCleanupFiles(t, filepath.Join(dir, ".terraform.lock.hcl"), 1000)
		if err := os.WriteFile(filepath.Join(dir, "terraform.tfstate"), []byte(dir), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("DEMO_RUN_DIR", runDir)
	t.Setenv("DEMO_TF_DIR", tfDir)
	d, err := newDemo(io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() { done <- d.skipInit() }()
	waitForDemoRemoval(t, filepath.Join(tfDir, ".terraform.lock.hcl", "0000"))
	if err := os.Rename(tfDir, filepath.Join(root, "checked")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, tfDir); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".terraform.lock.hcl/0001", "terraform.tfstate"} {
		if _, err := os.Stat(filepath.Join(tfDir, name)); err != nil {
			t.Errorf("cleanup followed the directory swap to %s: %v", name, err)
		}
	}
}

func TestDemoCleanupDoesNotFollowTerraformSymlinkSwapAfterOwnershipCheck(t *testing.T) {
	root := t.TempDir()
	runDir, tfDir := filepath.Join(root, "run"), filepath.Join(root, "run", "terraform")
	outside := filepath.Join(root, "outside")
	for _, dir := range []string{tfDir, outside} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	state := filepath.Join(outside, "terraform.tfstate")
	if err := os.WriteFile(state, []byte("keep me"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEMO_RUN_DIR", runDir)
	t.Setenv("DEMO_TF_DIR", tfDir)
	d, err := newDemo(io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	d.afterOwnership = func() {
		if err := os.Remove(tfDir); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, tfDir); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.skipInit(); err != nil {
		t.Logf("cleanup stopped after the directory swap: %v", err)
	}
	if got, err := os.ReadFile(state); err != nil || string(got) != "keep me" {
		t.Fatalf("external state after symlink swap = %q, %v; want it preserved", got, err)
	}
}

func TestDemoCleanupDoesNotFollowRunDirectorySwapAfterOwnershipCheck(t *testing.T) {
	root := t.TempDir()
	runDir, tfDir := filepath.Join(root, "run"), filepath.Join(root, "run", "terraform")
	checked := filepath.Join(root, "checked")
	replacement := filepath.Join(root, "replacement")
	for _, dir := range []string{tfDir, filepath.Join(replacement, "terraform")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	replacementState := filepath.Join(replacement, "terraform", "terraform.tfstate")
	if err := os.WriteFile(replacementState, []byte("keep me"), 0o600); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(runDir, "terraform", "terraform.tfstate")
	t.Setenv("DEMO_RUN_DIR", runDir)
	t.Setenv("DEMO_TF_DIR", tfDir)
	d, err := newDemo(io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	runRootOpens := 0
	d.openRoot = func(path string) (*os.Root, error) {
		if path == runDir {
			runRootOpens++
		}
		return os.OpenRoot(path)
	}
	d.afterOwnership = func() {
		if err := os.Rename(runDir, checked); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(replacement, runDir); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.skipInit(); err != nil {
		t.Logf("cleanup stopped after the run directory swap: %v", err)
	}
	if got, err := os.ReadFile(state); err != nil || string(got) != "keep me" {
		t.Fatalf("replacement state after run directory swap = %q, %v; want it preserved", got, err)
	}
	if runRootOpens != 1 {
		t.Errorf("run directory root opened %d times, want once", runRootOpens)
	}
}

func TestDemoRefusesStateThroughSymlinkedTerraformDirectory(t *testing.T) {
	root := t.TempDir()
	runDir := filepath.Join(root, "run")
	outside := filepath.Join(root, "outside")
	for _, dir := range []string{runDir, outside} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	state := filepath.Join(outside, "terraform.tfstate")
	if err := os.WriteFile(state, []byte("keep me"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(runDir, "terraform")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEMO_RUN_DIR", runDir)
	t.Setenv("DEMO_TF_DIR", filepath.Join(runDir, "terraform"))
	d, err := newDemo(io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.skipInit(); err == nil || !strings.Contains(err.Error(), "preexisting Terraform state or lock") {
		t.Fatalf("skipInit error = %v, want a preexisting-state refusal", err)
	}
	if got, err := os.ReadFile(state); err != nil || string(got) != "keep me" {
		t.Fatalf("external state = %q, %v; want it preserved", got, err)
	}
}

func TestDemoTextMatchesCurrentFake(t *testing.T) {
	raw, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	if !strings.Contains(text, "docs/guides/local-demo.md") {
		t.Error("the demo doesn't link to its current documentation")
	}
	for _, outdated := range []string{"Read the header of internal/tools/demo/main.go", "drops an empty tag map"} {
		if strings.Contains(text, outdated) {
			t.Errorf("the demo still contains outdated text %q", outdated)
		}
	}
	planText := strings.Join(strings.Fields(text), " ")
	for _, want := range []string{"format: uri-reference", "cluster and instance group lists omit their collection keys when empty"} {
		if !strings.Contains(planText, want) {
			t.Errorf("the demo plan caveat is missing %q", want)
		}
	}
	guide, err := os.ReadFile("../../../TESTING.md")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(strings.Fields(string(guide)), " "), "drops an empty tag map") {
		t.Error("TESTING.md still says the fake drops an empty tag map")
	}
	design, err := os.ReadFile("../../../docs/design/fake-api-behavior.md")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(design), "`format: uri-reference`") {
		t.Error("the fake API design guide does not identify the uri-reference format")
	}
}

func TestDemoWorkersIsTarget(t *testing.T) {
	for _, tc := range []struct{ name, setting, want, note string }{
		{"zero", "0", "worker_nodes=0", "worker pool 2 -> 0 nodes"},
		{"starting count", "2", "worker_nodes=2", "scale is a no-op"},
		{"default", "", "worker_nodes=4", "worker pool 2 -> 4 nodes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DEMO_WORKERS", tc.setting)
			dir := t.TempDir()
			calls := filepath.Join(dir, "calls")
			cli := filepath.Join(dir, "terraform")
			if err := os.WriteFile(cli, []byte("#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$DEMO_TEST_CALLS\"\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			var output strings.Builder
			pinned, err := execpath.PinTerraformCLI(cli)
			if err != nil {
				t.Fatal(err)
			}
			d := &demo{tfDir: dir, tfBin: pinned, env: append(os.Environ(), "DEMO_TEST_CALLS="+calls),
				stdout: io.Discard, stderr: io.Discard, out: cliout.New(&output), errOut: cliout.New(io.Discard)}
			vars, err := d.scaleAndReplan("http://127.0.0.1:1")
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(output.String(), tc.note) {
				t.Errorf("scale output doesn't contain %q:\n%s", tc.note, output.String())
			}
			if "worker_nodes="+vars.workers != tc.want {
				t.Errorf("scale variables = %q, want %q", vars, tc.want)
			}
			raw, err := os.ReadFile(calls)
			if err != nil {
				t.Fatal(err)
			}
			lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
			if len(lines) != 3 || !strings.HasPrefix(lines[0], "apply ") || !strings.HasPrefix(lines[1], "plan ") {
				t.Fatalf("calls = %q, want apply, plan and output", lines)
			}
			for _, line := range lines[:2] {
				if !strings.Contains(line, tc.want) {
					t.Errorf("call %q doesn't contain %q", line, tc.want)
				}
			}
		})
	}
}

func TestDemoSessionReturnsShellStatus(t *testing.T) {
	bin := demoBinary(t)
	modcache, err := exec.Command("go", "env", "GOMODCACHE").Output()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOMODCACHE", strings.TrimSpace(string(modcache)))
	t.Setenv("GOCACHE", "")

	t.Run("shell exit", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "run")
		t.Cleanup(func() { _, _ = runDemo(t, bin, dir, "", "down") })
		out, status := runDemoStatus(t, bin, dir, "exit 7\n", nil, "session")
		if status != 7 || !strings.Contains(out, "stopped the owned fake control plane") {
			t.Fatalf("session exit = %d, want 7 and a shutdown:\n%s", status, out)
		}
	})

	t.Run("shell launch failure", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "run")
		t.Cleanup(func() { _, _ = runDemo(t, bin, dir, "", "down") })
		var path []string
		for _, entry := range filepath.SplitList(os.Getenv("PATH")) {
			mirror := filepath.Join(t.TempDir(), "bin")
			if err := os.MkdirAll(mirror, 0o750); err != nil {
				t.Fatal(err)
			}
			entries, err := os.ReadDir(entry)
			if err != nil {
				continue
			}
			for _, item := range entries {
				if item.Name() != "bash" {
					if err := os.Symlink(filepath.Join(entry, item.Name()), filepath.Join(mirror, item.Name())); err != nil {
						t.Fatal(err)
					}
				}
			}
			path = append(path, mirror)
		}
		out, status := runDemoStatus(t, bin, dir, "", []string{"PATH=" + strings.Join(path, string(os.PathListSeparator))}, "session")
		if status != 1 || !strings.Contains(out, "could not start bash") || !strings.Contains(out, "stopped the owned fake control plane") {
			t.Fatalf("session launch failure exit = %d:\n%s", status, out)
		}
	})
}

func TestDemoSessionPreservesSignalStatusAndReportsCleanupFailure(t *testing.T) {
	bin := demoBinary(t)
	cachePaths, err := exec.Command("go", "env", "GOCACHE", "GOMODCACHE").Output()
	if err != nil {
		t.Fatal(err)
	}
	cache, modcache, _ := strings.Cut(strings.TrimSpace(string(cachePaths)), "\n")
	t.Setenv("GOCACHE", cache)
	t.Setenv("GOMODCACHE", modcache)
	for _, tc := range []struct {
		name, stdin      string
		messages         []string
		shutdown, status int
	}{
		{"signaled shell", "kill -KILL $$\n", []string{"stopped the owned fake control plane"}, http.StatusAccepted, 137},
		{"shell and cleanup fail", "exit 7\n", []string{"exit status 7", "rejected owner-token shutdown (HTTP 500)"}, http.StatusInternalServerError, 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shutdownDone := make(chan error, 1)
			srv := httptest.NewUnstartedServer(nil)
			srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/_harness/ready":
					w.WriteHeader(http.StatusNoContent)
				case "/_harness/shutdown":
					w.WriteHeader(tc.shutdown)
					if tc.shutdown == http.StatusAccepted {
						go func() { shutdownDone <- srv.Config.Shutdown(context.Background()) }()
					}
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			})
			srv.Start()
			t.Cleanup(srv.Close)
			dir := t.TempDir()
			for name, body := range map[string]string{
				"endpoint": srv.URL + "\n",
				"fake-secrets.env": "FAKE_OWNER_TOKEN=x\nFAKE_CLIENT_ID=x\nFAKE_CLIENT_SECRET=x\n" +
					"FAKE_PROJECT_CLIENT_ID=x\nFAKE_PROJECT_CLIENT_SECRET=x\n",
			} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			out, status := runDemoStatus(t, bin, dir, tc.stdin, []string{"TF_BIN=false"}, "session")
			if tc.shutdown == http.StatusAccepted {
				select {
				case shutdownErr := <-shutdownDone:
					if shutdownErr != nil {
						t.Errorf("shutting down the test server: %v", shutdownErr)
					}
				case <-time.After(10 * time.Second):
					t.Fatal("the demo never called shutdown")
				}
			}
			if status != tc.status {
				t.Fatalf("session exit = %d, want %d:\n%s", status, tc.status, out)
			}
			for _, message := range tc.messages {
				if !strings.Contains(out, message) {
					t.Errorf("session output doesn't report %q:\n%s", message, out)
				}
			}
		})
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

func TestPrivateDirTightensExistingPermissions(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "run")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := privateDir(dir); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Fatalf("private directory mode = %04o, want 0700", info.Mode().Perm())
	}
}
