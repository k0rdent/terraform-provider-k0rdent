//go:build unix

package acceptance

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
)

const stateDuringKill = `{"version":4,"serial":2}`

func TestKillAllowsAStateWriteThatStartsRightBeforeTheSignal(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	file := filepath.Join(dir, "terraform.tfstate")
	writeFile(t, file, stateDuringKill)
	launcher := filepath.Join(dir, "writer")
	if err := os.WriteFile(launcher, []byte("#!/bin/sh\nexec \"$ACC_KILL_TEST_BIN\" -test.run=^TestKillStateWriter$\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	p := interruptedPost{c: &cliRun{dir: dir, terraform: launcher, t: t,
		env: []string{"TF_ACC=", "ACC_KILL_STATE_WRITER=" + dir, "ACC_KILL_TEST_BIN=" + os.Args[0]}}}
	p.start(t)
	signal := p.signal
	var started sync.Once
	p.signal = func(sig syscall.Signal) {
		started.Do(func() {
			writeFile(t, filepath.Join(dir, "start"), "")
			if !testwait.Within(t.Context(), 10*time.Second, 5*time.Millisecond, func(context.Context) bool {
				info, err := os.Stat(file)
				return err == nil && info.Size() == 0
			}) {
				t.Fatal("the writer did not truncate the state file")
			}
		})
		if sig == syscall.SIGCONT {
			writeFile(t, filepath.Join(dir, "finish"), "")
		}
		signal(sig)
	}
	killed := false
	t.Cleanup(func() {
		if !killed && !p.stopsWithin(time.Millisecond) {
			if err := syscall.Kill(-p.pid, syscall.SIGKILL); err != nil && err != syscall.ESRCH {
				t.Errorf("stop the state writer: %v", err)
			}
		}
	})
	out := p.kill(t)
	killed = true
	if !strings.Contains(out, "signal: killed") {
		t.Fatalf("the writer exited without SIGKILL:\n%s", out)
	}
	raw, err := os.ReadFile(file)
	if err != nil || string(raw) != stateDuringKill {
		t.Fatalf("kill lost the state file: it has %d bytes, read error %v", len(raw), err)
	}
}

func TestKillStateWriter(t *testing.T) {
	t.Parallel()
	dir := os.Getenv("ACC_KILL_STATE_WRITER")
	if dir == "" {
		return
	}
	for _, name := range []string{"start", "finish"} {
		if !testwait.Within(t.Context(), 15*time.Second, 5*time.Millisecond, func(context.Context) bool {
			_, err := os.Stat(filepath.Join(dir, name))
			return err == nil
		}) {
			t.Fatalf("writer did not receive %s", name)
		}
		if name == "start" {
			writeFile(t, filepath.Join(dir, "terraform.tfstate"), "")
		}
	}
	writeFile(t, filepath.Join(dir, "terraform.tfstate"), stateDuringKill)
	timer := time.NewTimer(45 * time.Second)
	defer timer.Stop()
	select {
	case <-t.Context().Done():
	case <-timer.C:
		t.Fatal("the writer did not receive SIGKILL")
	}
}

func TestKillStateWriterExitsWithoutSignal(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "start"), "")
	writeFile(t, filepath.Join(dir, "finish"), "")
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestKillStateWriter$")
	cmd.Env = append(os.Environ(), "TF_ACC=", "ACC_KILL_STATE_WRITER="+dir)
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "the writer did not receive SIGKILL") {
		t.Fatalf("the writer should time out on its own: %v\n%s", err, out)
	}
}
