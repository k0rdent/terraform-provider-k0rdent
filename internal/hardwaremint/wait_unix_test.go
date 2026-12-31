//go:build unix && !aix && !solaris

package hardwaremint

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestWaitClaimsOneTurnAndHonorsCancellation(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "hardware-mints")
	if err := Wait(t.Context(), path); err != nil {
		t.Fatal(err)
	}
	if delay, err := take(path); err != nil || delay <= 0 || delay > spacing {
		t.Fatalf("the next turn waits %s, %v, want a delay within %s", delay, err, spacing)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := Wait(ctx, path); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled wait returned %v", err)
	}
}

func TestWaitHonorsTheScheduleAndCancellation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hardware-mints")
	if err := Wait(t.Context(), path); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != 1 || info.Mode().Perm() != 0o600 {
		t.Fatalf("the first mint wrote a schedule of %d bytes with mode %o", info.Size(), info.Mode().Perm())
	}
	last := time.Now().Add(time.Hour)
	if err := os.Chtimes(path, last, last); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	if err := Wait(ctx, path); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("waiting for the next mint returned %v", err)
	}
}
