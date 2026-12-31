//go:build unix && !aix && !solaris

package main

import (
	"context"
	"errors"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
)

func TestHardwareFullExampleFinishesCleanupAfterCancel(t *testing.T) {
	dir := t.TempDir()
	mock := "#!/bin/sh\nexec \"$RELEASE_CLEANUP_TEST\" -test.run '^TestHardwareSlowCleanupHelper$'\n"
	if err := os.WriteFile(filepath.Join(dir, "make"), []byte(mock), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	d := &hardwareReleaseDriver{directory: dir, report: io.Discard, progressMu: &sync.Mutex{},
		do: env{"PATH": dir, "RELEASE_CLEANUP_TEST": os.Args[0], "RELEASE_CLEANUP_DIR": dir}}
	d.owner = d
	d.progress.InFlight = map[string]int{}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- d.runMake(ctx, fixtureStep(stepRest), []string{targetRestReal}, nil) }()
	if !testwait.Within(ctx, 5*time.Second, 10*time.Millisecond, func(context.Context) bool {
		_, err := os.Stat(filepath.Join(dir, "ready"))
		return err == nil
	}) {
		t.Fatal("the step did not start")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled step returned %v", err)
		}
	case <-time.After(55 * time.Second):
		t.Fatal("the step did not finish after cleanup")
	}
	if _, err := os.Stat(filepath.Join(dir, "clean")); err != nil {
		t.Fatalf("the step exited before its own cleanup finished: %v", err)
	}
}

func TestHardwareSlowCleanupHelper(t *testing.T) {
	dir := os.Getenv("RELEASE_CLEANUP_DIR")
	if dir == "" {
		return
	}
	interrupt := make(chan os.Signal, 1)
	signal.Notify(interrupt, syscall.SIGINT)
	defer signal.Stop(interrupt)
	if err := os.WriteFile(filepath.Join(dir, "ready"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	<-interrupt
	<-time.After(46 * time.Second)
	if err := os.WriteFile(filepath.Join(dir, "clean"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
}
