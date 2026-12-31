//go:build unix

package realapi

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
)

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
