//go:build unix && !aix && !solaris

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
)

const hardwareCancellationHelper = "GO_WANT_HARDWARE_CANCELLATION_HELPER"

func TestHardwareCancellationHelper(t *testing.T) {
	mode := os.Getenv(hardwareCancellationHelper)
	if mode == "" {
		return
	}
	marker := os.Getenv("HARDWARE_CANCELLATION_MARKER")
	if mode == "child" {
		signal.Ignore(syscall.SIGINT)
		ready := os.NewFile(3, "ready")
		if _, err := ready.Write([]byte{1}); err != nil {
			t.Fatal(err)
		}
		_ = ready.Close()
		cleanupDelay := time.NewTimer(600 * time.Millisecond)
		defer cleanupDelay.Stop()
		<-cleanupDelay.C
		if err := os.WriteFile(marker, []byte("cleanup complete"), 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}

	interrupted := make(chan os.Signal, 1)
	signal.Notify(interrupted, syscall.SIGINT)
	defer signal.Stop(interrupted)
	readyRead, readyWrite, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	child := exec.Command(os.Args[0], "-test.run=^TestHardwareCancellationHelper$")
	child.Env = append(os.Environ(), hardwareCancellationHelper+"=child", "HARDWARE_CANCELLATION_MARKER="+marker)
	child.ExtraFiles = []*os.File{readyWrite}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	_ = readyWrite.Close()
	var ready [1]byte
	if _, err := readyRead.Read(ready[:]); err != nil {
		t.Fatal(err)
	}
	_ = readyRead.Close()
	if err := os.WriteFile(os.Getenv("HARDWARE_CANCELLATION_READY"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	<-interrupted
}

func TestHardwareCancellationWaitsForGroupCleanup(t *testing.T) {
	marker, elapsed, err := runCancellationFixture(t, time.Second)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation error = %v", err)
	}
	if elapsed < 150*time.Millisecond {
		t.Fatalf("cancellation returned after %s before child cleanup", elapsed)
	}
	if body, err := os.ReadFile(marker); err != nil || string(body) != "cleanup complete" {
		t.Fatalf("cleanup marker = %q, error %v", body, err)
	}
}

func TestHardwareCancellationKillsStubbornChildrenAtDeadline(t *testing.T) {
	marker, elapsed, err := runCancellationFixture(t, 100*time.Millisecond)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation error = %v", err)
	}
	if elapsed < 80*time.Millisecond || elapsed > 400*time.Millisecond {
		t.Fatalf("forced kill happened after %s, want the 100ms deadline", elapsed)
	}
	markerDelay := time.NewTimer(650 * time.Millisecond)
	defer markerDelay.Stop()
	<-markerDelay.C
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stubborn child wrote its marker after the forced kill: %v", err)
	}
}

func runCancellationFixture(t *testing.T, grace time.Duration) (string, time.Duration, error) {
	t.Helper()
	directory := t.TempDir()
	marker := filepath.Join(directory, "cleanup")
	ready := filepath.Join(directory, "ready")
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	cmd := exec.Command(os.Args[0], "-test.run=^TestHardwareCancellationHelper$")
	cmd.Env = append(os.Environ(),
		hardwareCancellationHelper+"=leader",
		"HARDWARE_CANCELLATION_MARKER="+marker,
		"HARDWARE_CANCELLATION_READY="+ready,
	)
	done := make(chan error, 1)
	go func() { done <- runHardwareProcess(ctx, cmd, grace) }()
	deadline := time.After(5 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("helper exited before it was ready: %v", err)
		case <-deadline:
			t.Fatal("helper did not become ready")
		case <-time.After(10 * time.Millisecond):
		}
	}
	started := time.Now()
	cancel()
	select {
	case err := <-done:
		return marker, time.Since(started), err
	case <-time.After(5 * time.Second):
		t.Fatalf("cancellation did not return after %s grace", grace)
		return "", 0, nil
	}
}

func TestRunMakeRejectsASkippedRequiredReleaseCase(t *testing.T) {
	directory := t.TempDir()
	script := "#!/bin/sh\nprintf '%s\\n' '    --- SKIP: TestAccPipeline_PreviousReleaseCluster/walkthrough/cluster/one-cluster/token-move-and-adoption (0.0s)'\n"
	if err := os.WriteFile(filepath.Join(directory, "make"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", directory)
	var report bytes.Buffer
	driver := hardwareReleaseDriver{do: env{"PATH": directory}, directory: directory, report: &report}
	err := driver.runMake(t.Context(), releaseStep{CLI: hardwareTerraform, Step: stepUpgrade}, []string{"upgrade-test-real"}, nil)
	if err == nil || !strings.Contains(err.Error(), "was skipped") {
		t.Fatalf("successful make with a skipped required test returned %v", err)
	}
}

func TestEvidenceLiveGroup(t *testing.T) {
	d, s := evidenceDriver(t)
	raw, err := json.Marshal(d.progress)
	if err != nil {
		t.Fatal(err)
	}
	var saved map[string]any
	if err = json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	saved["in_flight"] = map[string]int{"upgrade": syscall.Getpgrp()}
	if err = writeHardwareJSON(filepath.Join(s.proof, hardwareProgressFile), saved); err != nil {
		t.Fatal(err)
	}
	if err = d.loadProgress(); err == nil || !strings.Contains(err.Error(), "process group") {
		t.Errorf("resumed with live group: %v", err)
	}
}

func TestAttemptWaitsForHelper(t *testing.T) {
	d, _ := evidenceDriver(t)
	// The helper has one last command to run after its parent is reaped.
	cmd := exec.Command("/bin/sh", "-c", `(while kill -0 "$$" 2>/dev/null; do :; done; exec "$1" -test.run='^$') &`, "helper", os.Args[0])
	if err := d.runChild(t.Context(), cmd, upgradeStep, "attempt"); err != nil {
		t.Fatal(err)
	}
	if len(d.progress.InFlight) != 0 {
		t.Errorf("finished helper still in flight: %v", d.progress.InFlight)
	}
}

func TestAttemptStuckHelper(t *testing.T) {
	d, _ := evidenceDriver(t)
	d.groupGrace = 20 * time.Millisecond
	// Hold the helper in the group until the test closes the pipe.
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer writer.Close()
	cmd := exec.Command("/bin/sh", "-c", "cat <&1 >/dev/null & exit 7")
	cmd.Stdout = reader
	err = d.runChild(t.Context(), cmd, upgradeStep, "attempt")
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 7 || !strings.Contains(err.Error(), "still running") {
		t.Errorf("want child exit 7 and surviving group, got %v", err)
	}
	var saved hardwareProgress
	if err := json.Unmarshal(readFile(t, filepath.Join(d.directory, hardwareProgressFile)), &saved); err != nil {
		t.Fatal(err)
	}
	if pid := saved.InFlight["attempt"]; pid <= 0 || !hardwareGroupAlive(pid) || d.progress.InFlight["attempt"] != pid {
		t.Errorf("lost live helper group: %v", saved.InFlight)
	}
}

// TestNothingCleansUpBesideADetachedChild checks that cleanup waits for a child
// in a separate process group. Checking the interrupted step's group alone
// can't establish that Terraform exited.
func TestNothingCleansUpBesideADetachedChild(t *testing.T) {
	d, _ := evidenceDriver(t)
	d.groupGrace = 20 * time.Millisecond
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	cmd := exec.Command("/bin/bash", "-c", "set -m; cat <&1 >/dev/null & exit 0")
	cmd.Stdout = reader
	if err := d.runChild(t.Context(), cmd, upgradeStep, "attempt"); err != nil {
		t.Fatalf("the step's own group ended, and it returned %v", err)
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	if err := d.checkResume(d.progress); err == nil || !strings.Contains(err.Error(), "still running") {
		t.Errorf("a resume beside the detached child returned %v", err)
	}
	sweep := exec.Command("/bin/sh", "-c", "exit 0")
	if err := d.runChild(t.Context(), sweep, releaseStep{hardwareTerraform, stepSweep}, "sweep"); err == nil {
		t.Error("the sweep started beside the detached child")
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if !testwait.Within(t.Context(), 10*time.Second, 10*time.Millisecond, func(context.Context) bool { return d.childrenGone() == nil }) {
		t.Error("the lock outlived the detached child")
	}
}

func TestClosingTheHardwareLockReleasesItForAnInheritedCopy(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	lock, err := lockHardwareDirectory(dir)
	if err != nil {
		t.Fatal(err)
	}
	inherited, err := syscall.Dup(int(lock.file.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(inherited)
	if err = lock.Close(); err != nil {
		t.Fatal(err)
	}
	next, err := lockHardwareDirectory(dir)
	if err != nil {
		t.Fatalf("the closed lock is still held: %v", err)
	}
	if err := next.Close(); err != nil {
		t.Error(err)
	}
}
