package realapi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
)

func TestWalkthroughRecordsBlockedReplan(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	examples := filepath.Join(root, "examples")
	if err := os.MkdirAll(filepath.Join(examples, "full"), 0o700); err != nil {
		t.Fatal(err)
	}
	runDir := filepath.Join(root, "run")
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(runDir, "full-everything-replan.log"), 0o700); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(root, "terraform")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil { //nolint:gosec // a successful Terraform stub
		t.Fatal(err)
	}
	var out bytes.Buffer
	o := newOutput(&out, &out)
	runner := &tfRun{o: o, bin: bin, dir: runDir}
	w := walkthroughRun{runner: runner, examples: examples, mode: kindFake, prefix: "test"}
	err := w.run(context.Background(), fullEverything)
	if err == nil || !strings.Contains(err.Error(), "full-everything-replan.log") {
		t.Errorf("walkthrough discarded the blocked replan: %v", err)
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
		if err := os.WriteFile(bin, []byte(script), 0o700); err != nil { //nolint:gosec // a silent helper stub
			t.Fatal(err)
		}
		return bin, pid
	}
	t.Run("startup deadline", func(t *testing.T) {
		bin, pid := helper(12)
		began := time.Now()
		server, err := start(context.Background(), bin, filepath.Join(t.TempDir(), "helper.log"))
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
			server, err := start(ctx, bin, log)
			done <- result{server: server, err: err}
		}()
		if !testwait.Within(t.Context(), 10*time.Second, time.Millisecond, func() bool {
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
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil { //nolint:gosec // a local helper stub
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
			s, err := start(t.Context(), bin, filepath.Join(dir, tc.name+".log"), pid, tc.announcement)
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
	r := &tfRun{o: newOutput(&out, &out), bin: filepath.Join(dir, "missing"), dir: dir}
	if err := r.step(context.Background(), "broken", dir, "apply"); err == nil {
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
