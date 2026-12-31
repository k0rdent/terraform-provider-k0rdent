//go:build linux || darwin

package main

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
)

const hardwareRecoveryTestChild = "RELEASE_RECOVERY_TEST_CHILD"

func TestHardwareDetachedChildRecoveryCommands(t *testing.T) {
	if os.Getenv(hardwareRecoveryTestChild) == "1" {
		if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
			t.Fatal(err)
		}
		return
	}
	d := hardwareReleaseDriver{directory: t.TempDir()}
	cmd := startHardwareRecoveryTestChild(t, d.directory)
	pid := strconv.Itoa(cmd.Process.Pid)
	inspect := []string{"-p", pid, "-o", "pid=", "-o", "args="}
	stop := []string{"-TERM", pid}
	refusal := d.childrenGone()
	if refusal == nil || !strings.Contains(refusal.Error(), "ps "+strings.Join(inspect, " ")) ||
		!strings.Contains(refusal.Error(), "kill "+strings.Join(stop, " ")) {
		t.Fatalf("refusal for detached process %s gave no working commands: %v", pid, refusal)
	}
	if out, err := exec.CommandContext(t.Context(), "ps", inspect...).CombinedOutput(); err != nil ||
		!strings.HasPrefix(strings.TrimSpace(string(out)), pid+" ") {
		t.Fatalf("inspect detached process %s: %v\n%s", pid, err, out)
	}
	if out, err := exec.CommandContext(t.Context(), "kill", stop...).CombinedOutput(); err != nil {
		t.Fatalf("stop detached process %s: %v\n%s", pid, err, out)
	}
	var exit *exec.ExitError
	if err := cmd.Wait(); !errors.As(err, &exit) {
		t.Fatalf("the detached process should exit on SIGTERM, got %v", err)
	}
	if err := d.childrenGone(); err != nil {
		t.Fatalf("cleanup is still blocked after stopping the detached process: %v", err)
	}
}

func startHardwareRecoveryTestChild(t *testing.T, dir string) *exec.Cmd {
	t.Helper()
	lock, err := realapi.OpenHardwareChildLock(dir)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestHardwareDetachedChildRecoveryCommands$")
	cmd.Env = append(cmd.Environ(), hardwareRecoveryTestChild+"=1")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(errors.Join(err, lock.Close()))
	}
	t.Cleanup(func() { _ = stdin.Close() })
	markErr := markHardwareChild(cmd, lock)
	if err := errors.Join(markErr, lock.Close()); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState != nil {
			return
		}
		if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			t.Error(err)
		}
		var exit *exec.ExitError
		if err := cmd.Wait(); err != nil && !errors.As(err, &exit) {
			t.Error(err)
		}
	})
	return cmd
}
