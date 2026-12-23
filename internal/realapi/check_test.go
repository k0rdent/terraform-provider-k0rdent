package realapi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
)

func TestWalkthroughRecordsBlockedReplan(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	examples := filepath.Join(root, "examples")
	if err := os.MkdirAll(filepath.Join(examples, "full"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(examples, "full", "terraform.tfvars"), []byte("build = {\n  cluster = true\n  instance_group = true\n  file_store = true\n  vpc_peering = true\n}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runDir := filepath.Join(root, "run")
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDir, "terraform.tfvars"), []byte(""), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(runDir, "full-everything-replan.log"), 0o700); err != nil {
		t.Fatal(err)
	}
	succeeds, err := exec.LookPath("true")
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	o := newOutput(&out, &out)
	runner := &tfRun{o: o, bin: testTerraformCLI(t, succeeds), dir: runDir, env: testKindPoolCatalog(t, fakePoolMetadataType)}
	w := walkthroughRun{runner: runner, examples: examples, mode: kindFake, prefix: "test"}
	w.pick.Region = "local"
	err = w.run(context.Background(), fullEverything)
	if err == nil || !strings.Contains(err.Error(), "full-everything-replan.log") {
		t.Errorf("walkthrough discarded the blocked replan: %v\n%s", err, readText(filepath.Join(runDir, "full-everything-tfvars.log")))
	}
	steps, readErr := os.ReadFile(filepath.Join(runDir, "steps"))
	if readErr != nil {
		t.Fatal(readErr)
	}
	for _, want := range []string{"full-everything-apply 0", "full-everything-replan 1", "full-everything-destroy 0"} {
		if !strings.Contains(string(steps), want) {
			t.Errorf("step journal lacks %q:\n%s", want, steps)
		}
	}
	if passed(o, runDir, "walkthrough") {
		t.Error("walkthrough passed without a successful replan")
	}
}

func TestPassedRejectsUnreadableSteps(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	o := newOutput(&out, &out)
	if passed(o, t.TempDir(), "walkthrough") {
		t.Errorf("walkthrough passed with no readable step journal: %s", out.String())
	}
}

func TestPassedRequiresStepEvidence(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, journal string
		want          bool
	}{
		{name: "empty"},
		{name: "whitespace", journal: " \n\t\n"},
		{name: "successful step", journal: "look 0\n", want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "steps"), []byte(tc.journal), 0o600); err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			if got := passed(newOutput(&out, &out), dir, "walkthrough"); got != tc.want {
				t.Errorf("passed = %t, want %t. Output: %s", got, tc.want, out.String())
			}
		})
	}
}

func TestStartBoundsSilentHelperAndCancellation(t *testing.T) {
	helper := func(seconds int) (string, string) {
		t.Helper()
		dir := t.TempDir()
		bin, pid := filepath.Join(dir, "silent"), filepath.Join(dir, "pid")
		script := fmt.Sprintf("#!/bin/sh\nprintf '%%d\\n' $$ > %q\nexec /bin/sleep %d\n", pid, seconds)
		if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		return bin, pid
	}
	t.Run("startup deadline", func(t *testing.T) {
		bin, pid := helper(12)
		began := time.Now()
		server, err := superviseServer(context.Background(), filepath.Join(t.TempDir(), "helper.log"), exec.Command(bin))
		if server != nil {
			server.stop()
		}
		if err == nil || time.Since(began) > 11*time.Second {
			t.Errorf("silent helper exceeded the startup bound: elapsed=%s err=%v", time.Since(began), err)
		}
		checkHelperReaped(t, pid)
	})
	t.Run("run cancellation", func(t *testing.T) {
		bin, pid := helper(12)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		type result struct {
			server *server
			err    error
		}
		done := make(chan result, 1)
		log := filepath.Join(t.TempDir(), "helper.log")
		go func() {
			server, err := superviseServer(ctx, log, exec.Command(bin))
			done <- result{server: server, err: err}
		}()
		if !testwait.Within(t.Context(), 10*time.Second, time.Millisecond, func(context.Context) bool {
			raw, err := os.ReadFile(pid)
			if err != nil {
				return false
			}
			var processID int
			_, err = fmt.Sscan(string(raw), &processID)
			return err == nil && processID > 0
		}) {
			t.Fatal("helper did not record its PID")
		}
		began := time.Now()
		cancel()
		got := <-done
		if got.server != nil {
			got.server.stop()
		}
		if got.err == nil || time.Since(began) > time.Second {
			t.Errorf("cancellation did not stop the silent helper promptly: elapsed=%s err=%v", time.Since(began), got.err)
		}
		checkHelperReaped(t, pid)
	})
}

func TestStartValidatesHelperAnnouncement(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "helper")
	script := "#!/bin/sh\nprintf '%d\\n' $$ > \"$1\"\nprintf '%s\\n' \"$2\"\nexec /bin/sleep 20\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, announcement string
		valid              bool
	}{
		{name: "blank"},
		{name: "relative", announcement: "/ready"},
		{name: "no host", announcement: "http://:8080"},
		{name: "wrong scheme", announcement: "ftp://127.0.0.1:8080"},
		{name: "valid", announcement: "http://127.0.0.1:8080", valid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pid := filepath.Join(dir, tc.name+".pid")
			s, err := superviseServer(t.Context(), filepath.Join(dir, tc.name+".log"), exec.Command(bin, pid, tc.announcement))
			if s != nil {
				t.Cleanup(s.stop)
			}
			if !tc.valid {
				if s != nil || err == nil {
					t.Fatal("helper startup succeeded with an invalid announcement")
				}
				checkHelperReaped(t, pid)
				return
			}
			if err != nil || s == nil || s.url != tc.announcement {
				t.Fatalf("helper did not announce its URL: %v", err)
			}
			stderr, ok := s.cmd.Stderr.(*os.File)
			if !ok {
				t.Fatalf("helper stderr has type %T, want *os.File", s.cmd.Stderr)
			}
			if _, statErr := stderr.Stat(); !errors.Is(statErr, os.ErrClosed) {
				t.Errorf("parent still holds the helper's stderr log open: stat returned %v", statErr)
			}
		})
	}
}

func checkHelperReaped(t *testing.T, pidPath string) {
	t.Helper()
	raw, err := os.ReadFile(pidPath)
	if err != nil {
		t.Fatal(err)
	}
	var pid int
	if _, err := fmt.Sscan(string(raw), &pid); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(pid, 0); err == nil {
		t.Errorf("helper process %d was not reaped", pid)
	}
}

func TestStepRecordsProcessStartFailure(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	var out bytes.Buffer
	r := &tfRun{o: newOutput(&out, &out), dir: dir}
	if err := r.step(context.Background(), "broken", dir, tfAction{operation: tfApply}); err == nil {
		t.Fatal("a missing Terraform binary started")
	}
	steps, err := os.ReadFile(filepath.Join(dir, "steps"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(steps)) != "broken 1" {
		t.Errorf("steps = %q, want the failed process start", steps)
	}
}

func catalogResponse(body string) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
}

func TestListAllHonorsReportedTotal(t *testing.T) {
	t.Run("stop at the reported total", func(t *testing.T) {
		calls := 0
		all, err := listAll(t.Context(), "items", func(context.Context, int) (*http.Response, error) {
			calls++
			if calls == 1 {
				return catalogResponse(`{"items":[{"id":"row"}],"totalCount":1}`)
			}
			return catalogResponse(`{"items":[],"totalCount":1}`)
		})
		if err != nil || len(all) != 1 || calls != 1 {
			t.Fatalf("reported total returned %d rows after %d calls, err=%v", len(all), calls, err)
		}
	})

	t.Run("reject an early empty page", func(t *testing.T) {
		all, err := listAll(t.Context(), "items", func(context.Context, int) (*http.Response, error) {
			return catalogResponse(`{"items":[],"totalCount":1}`)
		})
		if err == nil || !strings.Contains(err.Error(), "0 of 1 reported rows") {
			t.Fatalf("an empty page before the reported total returned %d rows, err=%v", len(all), err)
		}
	})

	t.Run("empty page fallback without a total", func(t *testing.T) {
		calls := 0
		all, err := listAll(t.Context(), "items", func(context.Context, int) (*http.Response, error) {
			calls++
			if calls == 1 {
				return catalogResponse(`{"items":[{"id":"row"}]}`)
			}
			return catalogResponse(`{"items":[]}`)
		})
		if err != nil || len(all) != 1 || calls != 2 {
			t.Fatalf("empty-page fallback returned %d rows after %d calls, err=%v", len(all), calls, err)
		}
	})
}

func TestListAllRejectsTruncatedReportedCatalog(t *testing.T) {
	calls := 0
	rows := strings.Repeat(`{"id":"row"},`, 99) + `{"id":"row"}`
	all, err := listAll(t.Context(), "items", func(context.Context, int) (*http.Response, error) {
		calls++
		return catalogResponse(fmt.Sprintf(`{"items":[%s],"totalCount":5001}`, rows))
	})
	if err == nil || !strings.Contains(err.Error(), "50 pages") || len(all) != 5000 || calls != 50 {
		t.Fatalf("truncated catalog returned %d rows after %d calls, err=%v", len(all), calls, err)
	}
}

func TestLiveOutputReadsOnlyStdout(t *testing.T) {
	for _, outputExit := range []int{0, 7} {
		t.Run(fmt.Sprintf("exit %d", outputExit), func(t *testing.T) {
			repo := t.TempDir()
			write(t, filepath.Join(repo, "examples/live/main.tf"), "")
			bin := t.TempDir()
			stub(t, bin, "go", `case "$1" in env) echo test ;; build) while [ $# -gt 0 ]; do [ "$1" = -o ] && { : > "$2"; break; }; shift; done ;; esac`)
			tf := stub(t, bin, "tf", fmt.Sprintf(`case "$1" in
  version) echo "Terraform v1.99.0" ;;
  apply) printf '%%s' '`+testLiveState("00000000-0000-4000-8000-000000000001")+`' > terraform.tfstate ;;
  output) case "$*" in
    *worker_nodes*) printf 0 ;;
    *project*) printf '{"id":"p1"}'; printf '2026-12-08T00:00:00 [INFO] Terraform log\n' >&2; exit %d ;;
    *) printf '{}' ;;
  esac ;;
  state) exit 1 ;;
  destroy) exit 1 ;;
esac
exit 0`, outputExit))
			t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
			clean(t, "TF_BIN", tf, provider.EnvVar("ENDPOINT"), "https://example.invalid", provider.EnvVar("REGION"), "r1", provider.EnvVar("PROJECT"), "p1",
				provider.EnvVar("API_KEY"), "dummy-not-a-secret", "LIVE_CONFIRM", "example.invalid", "LIVE_UPGRADE", "0", "LIVE_MINT_PACE", "0")
			code, out := runMain(t, repo, "live", "run")
			if code == 0 {
				t.Fatalf("the fixture passed unexpectedly:\n%s", out)
			}
			if outputExit != 0 {
				if !strings.Contains(out, "terraform output project failed with exit 7") || strings.Contains(out, "could not read the project output: invalid character") {
					t.Errorf("a failed output command was decoded instead of rejected:\n%s", out)
				}
				return
			}
			if !strings.Contains(out, "could not remove the cluster from state") || strings.Contains(out, "could not read the project output") {
				t.Errorf("the valid project JSON did not decode:\n%s", out)
			}
			log := readText(filepath.Join(repo, ".live", "output-project.txt"))
			if !strings.Contains(log, "[INFO] Terraform log") || strings.Contains(log, `{"id":"p1"}`) {
				t.Errorf("the output log does not contain stderr alone: %q", log)
			}
		})
	}
}

func TestFixtureClaimTypeError(t *testing.T) {
	repo := t.TempDir()
	write(t, filepath.Join(repo, "examples/live/storage/main.tf"), "")
	bin := t.TempDir()
	stub(t, bin, "go", `case "$1" in env) echo test ;; build) while [ $# -gt 0 ]; do [ "$1" = -o ] && { : > "$2"; break; }; shift; done ;; esac`)
	tf := stub(t, bin, "tf", `case "$1" in
  version) echo "Terraform v1.99.0" ;;
  output) printf '{"namespace":7,"name":"claim","volume":"vol-1","storage_class":"fast"}' ;;
  plan) exit 1 ;;
  destroy) exit 1 ;;
esac
exit 0`)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	clean(t, "TF_BIN", tf, provider.EnvVar("ENDPOINT"), "https://example.invalid", provider.EnvVar("REGION"), "r1", provider.EnvVar("PROJECT"), "p1",
		provider.EnvVar("API_KEY"), "dummy-not-a-secret", "LIVE_CONFIRM", "example.invalid", "LIVE_CLUSTER", "tf-live-claim-type-error", "LIVE_MINT_PACE", "0")
	code, out := runMain(t, repo, "storage", "run")
	if code == 0 {
		t.Fatalf("invalid claim output passed:\n%s", out)
	}
	decodeWarning := strings.Contains(out, "could not read the claim output")
	boundPass := strings.Contains(readText(filepath.Join(repo, ".live", "storage", "results.txt")), "PASS  bound")
	if !decodeWarning || boundPass {
		t.Errorf("decode warning=%v, bound PASS=%v; invalid claim output must fail the bound step\n%s", decodeWarning, boundPass, out)
	}
}

func TestStorageOutputReadsOnlyStdout(t *testing.T) {
	for _, outputExit := range []int{0, 7} {
		t.Run(fmt.Sprintf("exit %d", outputExit), func(t *testing.T) {
			repo := t.TempDir()
			write(t, filepath.Join(repo, "examples/live/storage/main.tf"), "")
			bin := t.TempDir()
			stub(t, bin, "go", `case "$1" in env) echo test ;; build) while [ $# -gt 0 ]; do [ "$1" = -o ] && { : > "$2"; break; }; shift; done ;; esac`)
			tf := stub(t, bin, "tf", fmt.Sprintf(`case "$1" in
  version) echo "Terraform v1.99.0" ;;
  output) printf '{"namespace":"demo","name":"claim","volume":"vol-1","storage_class":"fast"}'; printf '2026-12-08T00:00:00 [INFO] Terraform log\n' >&2; exit %d ;;
  plan) exit 1 ;;
  destroy) exit 1 ;;
esac
exit 0`, outputExit))
			t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
			clean(t, "TF_BIN", tf, provider.EnvVar("ENDPOINT"), "https://example.invalid", provider.EnvVar("REGION"), "r1", provider.EnvVar("PROJECT"), "p1",
				provider.EnvVar("API_KEY"), "dummy-not-a-secret", "LIVE_CONFIRM", "example.invalid", "LIVE_CLUSTER", "tf-live-storage-output", "LIVE_MINT_PACE", "0")
			code, out := runMain(t, repo, "storage", "run")
			if code == 0 {
				t.Fatalf("the fixture passed unexpectedly:\n%s", out)
			}
			if outputExit != 0 {
				if !strings.Contains(out, "terraform output claim failed with exit 7") || strings.Contains(out, "could not read the claim output: invalid character") {
					t.Errorf("a failed output command was decoded instead of rejected:\n%s", out)
				}
				return
			}
			if !strings.Contains(out, "demo/claim bound to vol-1 through class fast") || strings.Contains(out, "could not read the claim output") {
				t.Errorf("the valid claim JSON did not decode:\n%s", out)
			}
			log := readText(filepath.Join(repo, ".live", "storage", "output-claim.txt"))
			if !strings.Contains(log, "[INFO] Terraform log") || strings.Contains(log, `"volume":"vol-1"`) {
				t.Errorf("the output log does not contain stderr alone: %q", log)
			}
		})
	}
}

func TestFixtureNamedBackup(t *testing.T) {
	dir := t.TempDir()
	named := filepath.Join(dir, "terraform.tfstate.before-upgrade.backup")
	numeric := filepath.Join(dir, "terraform.tfstate.3.backup")
	write(t, named, "user-named snapshot")
	write(t, numeric, "numeric backup")
	removeState(dir)
	if _, err := os.Stat(numeric); !os.IsNotExist(err) {
		t.Errorf("numeric backup survived cleanup: %v", err)
	}
	if got := readText(named); got != "user-named snapshot" {
		t.Errorf("named backup removed or changed: %q", got)
	}
}

func TestStateCleanupPreservesNamedSnapshots(t *testing.T) {
	dir := t.TempDir()
	removed := []string{
		"terraform.tfstate",
		"terraform.tfstate.backup",
		"terraform.tfstate.1.backup",
		"terraform.tfstate.2.backup",
		".terraform.lock.hcl",
	}
	for _, name := range removed {
		write(t, filepath.Join(dir, name), name)
	}
	write(t, filepath.Join(dir, "tfdata/state"), "runner data")
	saved := filepath.Join(dir, "terraform.tfstate.saved")
	write(t, saved, "named snapshot")

	removeState(dir, "tfdata", ".terraform.lock.hcl")

	for _, name := range removed {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Errorf("%s survives cleanup or returned an unexpected error: %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "tfdata")); !os.IsNotExist(err) {
		t.Errorf("the runner data directory survives cleanup or returned an unexpected error: %v", err)
	}
	if got := readText(saved); got != "named snapshot" {
		t.Errorf("the named snapshot was removed or changed: %q", got)
	}
}

func TestKindChildHasOwnProcessGroup(t *testing.T) {
	bin := t.TempDir()
	group := filepath.Join(t.TempDir(), "group")
	ready := filepath.Join(t.TempDir(), "ready")
	signals := filepath.Join(t.TempDir(), "signals")
	script := fmt.Sprintf(`#!/usr/bin/env python3
import os
import signal
import sys
import time

with open(%q, "w") as f:
    f.write(str(os.getpgid(os.getpid())))
def interrupted(signum, frame):
    with open(%q, "a") as f:
        f.write("interrupt\n")
    sys.exit(0)
signal.signal(signal.SIGINT, interrupted)
open(%q, "w").close()
while True:
    time.sleep(1)
`, group, signals, ready)
	tf := filepath.Join(bin, "tf")
	write(t, tf, script)
	if err := os.Chmod(tf, 0o700); err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	var out strings.Builder
	r := (&kindRunner{output: newOutput(&out, &out), bin: testTerraformCLI(t, tf), work: work}).terraform("kind", kindLeg{
		baseEnv: map[string]string{}, scope: map[string]string{}, walkthroughCredentials: map[string]string{},
	}, nil)
	if err := os.MkdirAll(r.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		testwait.Retry(ctx, 500, 0, func(int) (bool, time.Duration) {
			if _, err := os.Stat(ready); err == nil {
				cancel()
				return true, 0
			}
			return false, 10 * time.Millisecond
		})
	}()
	err := r.step(ctx, "apply", t.TempDir(), tfAction{operation: tfApply})
	if !errors.Is(err, errStopped) {
		t.Fatalf("interrupted kind step returned %v, want errStopped", err)
	}
	raw, err := os.ReadFile(group)
	if err != nil {
		t.Fatal(err)
	}
	childGroup, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	runnerGroup, err := syscall.Getpgid(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	if childGroup == runnerGroup {
		t.Errorf("runner and Terraform share process group %d", runnerGroup)
	}
	if got := strings.Count(readText(signals), "interrupt"); got != 1 {
		t.Errorf("Terraform received %d forwarded interrupts, want 1", got)
	}
}
