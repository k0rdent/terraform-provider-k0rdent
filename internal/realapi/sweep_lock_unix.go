//go:build unix && !aix && !solaris

package realapi

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

const sweepLockWait = 5 * time.Second

// lockSweepFile gives a writer time to finish its line, then reports contention.
func lockSweepFile(f *os.File) error {
	fd := int(f.Fd())
	deadline := time.NewTimer(sweepLockWait)
	defer deadline.Stop()
	retry := time.NewTicker(10 * time.Millisecond)
	defer retry.Stop()
	for {
		err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB)
		if err != syscall.EINTR && err != syscall.EWOULDBLOCK {
			return err
		}
		select {
		case <-deadline.C:
			return fmt.Errorf("waiting for the sweep list lock %q: %w", f.Name(), errors.Join(os.ErrDeadlineExceeded, err))
		case <-retry.C:
		}
	}
}

func openHardwareLockFile(path string) (*os.File, error) {
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	defer root.Close()
	f, err := root.OpenFile(filepath.Base(path), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if err == syscall.EWOULDBLOCK {
			return nil, errHardwareLocked
		}
		return nil, err
	}
	return f, nil
}
