package main

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
)

func TestDarwinResumeIgnoresAReusedHardwareGroup(t *testing.T) {
	leader := exec.CommandContext(t.Context(), "/bin/sleep", "60")
	leader.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := leader.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := leader.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			t.Error(err)
		}
		var exit *exec.ExitError
		if err := leader.Wait(); err != nil && !errors.As(err, &exit) {
			t.Error(err)
		}
	}()
	group := leader.Process.Pid
	birth, err := hardwareGroupBirth(group)
	if err != nil {
		t.Fatal(err)
	}
	if !recordedHardwareGroupAlive(group, birth) {
		t.Fatal("the live group did not match its own start time")
	}
	oldBirth, _, _ := strings.Cut(birth, ":")
	if recordedHardwareGroupAlive(group, oldBirth+":0.0") {
		t.Fatal("the live group matched a different start time")
	}
}

func TestDarwinResumeFindsADetachedChildThatClosedTheLock(t *testing.T) {
	if ready := os.Getenv("HARDWARE_DARWIN_TEST_READY"); ready != "" {
		if err := os.WriteFile(ready, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(io.Discard, os.Stdout); err != nil {
			t.Fatal(err)
		}
		return
	}
	d, _ := evidenceDriver(t)
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer writer.Close()
	ready := filepath.Join(t.TempDir(), "ready")
	cmd := exec.Command("/bin/bash", "-c", `set -m; (exec 3>&-; exec "$1" -test.run=^TestDarwinResumeFindsADetachedChildThatClosedTheLock$) & exit 0`, "detached", os.Args[0])
	cmd.Env = append(os.Environ(), "HARDWARE_DARWIN_TEST_READY="+ready)
	cmd.Stdout = reader
	if err := d.runChild(t.Context(), cmd, upgradeStep, "attempt"); err != nil {
		t.Fatal(err)
	}
	wait := func(check func(context.Context) bool) bool {
		return testwait.Within(t.Context(), 5*time.Second, 10*time.Millisecond, check)
	}
	if !wait(func(context.Context) bool { _, err := os.Stat(ready); return err == nil }) {
		t.Fatal("the detached process never reached the test")
	}
	if err := d.checkResume(d.progress); err == nil || !strings.Contains(err.Error(), "still running") {
		t.Errorf("resume beside the detached child returned %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if !wait(func(context.Context) bool { return d.childrenGone() == nil }) {
		t.Error("cleanup remained blocked after the detached child exited")
	}
}
