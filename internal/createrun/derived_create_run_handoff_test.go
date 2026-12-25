//go:build darwin || linux || windows

package createrun

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"testing"
	"time"
)

const (
	handoffEndpoint = "https://api.example.test"
	handoffObject   = "network/region/project/shared"
	handoffDirEnv   = "K0RDENT_TEST_HANDOFF_DIR"
)

func lockHandoff(t *testing.T, run *Run, limit time.Duration, object string) (func() error, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), limit)
	defer cancel()
	return run.LockHandoff(ctx, handoffEndpoint, object)
}

func requireHeld(t *testing.T, run *Run) {
	t.Helper()
	if _, err := lockHandoff(t, run, 50*time.Millisecond, handoffObject); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("locking a held object returned %v, want its deadline", err)
	}
}

func TestHandoffExcludesOtherProvidersUntilUnlock(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	first, second := newTestRun(t, dir), newTestRun(t, dir)
	unlock, err := lockHandoff(t, first, time.Minute, handoffObject)
	if err != nil {
		t.Fatal(err)
	}
	for _, run := range []*Run{first, second} {
		requireHeld(t, run)
	}
	other, err := lockHandoff(t, second, time.Minute, "network/region/project/other")
	if err != nil {
		t.Fatal(err)
	}
	if err = errors.Join(other(), unlock()); err != nil {
		t.Fatal(err)
	}
	again, err := lockHandoff(t, second, time.Minute, handoffObject)
	if err != nil {
		t.Fatal(err)
	}
	if err = again(); err != nil {
		t.Fatal(err)
	}
}

// It isn't parallel: starting the child copies every open lock for a moment,
// which would keep the leases other tests close looking live.
func TestAKilledProviderReleasesItsHandoff(t *testing.T) {
	if dir := os.Getenv(handoffDirEnv); dir != "" {
		if _, err := lockHandoff(t, &Run{dir: dir}, time.Minute, handoffObject); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stdout.WriteString("held"); err != nil {
			t.Fatal(err)
		}
		// The parent never writes, so this holds the object until it's killed.
		if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
			t.Fatal(err)
		}
		return
	}
	dir := t.TempDir()
	child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestAKilledProviderReleasesItsHandoff$")
	child.Env = append(os.Environ(), handoffDirEnv+"="+dir)
	stdin, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := stdin.Close(); closeErr != nil && !errors.Is(closeErr, os.ErrClosed) {
			t.Error(closeErr)
		}
	})
	out, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = child.Start(); err != nil {
		t.Fatal(err)
	}
	if _, err = io.ReadFull(out, make([]byte, len("held"))); err != nil {
		t.Fatalf("the child never held the object: %v", err)
	}
	run := newTestRun(t, dir)
	requireHeld(t, run)
	if err = child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err = child.Wait(); err == nil {
		t.Fatal("the killed child exited 0")
	}
	unlock, err := lockHandoff(t, run, 10*time.Second, handoffObject)
	if err != nil {
		t.Fatal(err)
	}
	if err = unlock(); err != nil {
		t.Fatal(err)
	}
}
