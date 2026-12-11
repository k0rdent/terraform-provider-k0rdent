//go:build unix && !aix && !solaris

package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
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
	child := exec.Command(os.Args[0], "-test.run=^TestHardwareCancellationHelper$") //nolint:gosec // this test's own helper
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
	cmd := exec.Command(os.Args[0], "-test.run=^TestHardwareCancellationHelper$") //nolint:gosec // this test's own helper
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
	script := "#!/bin/sh\nprintf '%s\\n' '    --- SKIP: TestAccPipeline_UpgradeFromPreviousRelease/walkthrough/cluster (0.0s)'\n"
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
