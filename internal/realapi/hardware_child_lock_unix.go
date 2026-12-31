//go:build unix && !aix && !solaris

package realapi

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// OpenHardwareChildLock opens the file that a cleanup tries to lock exclusively.
func OpenHardwareChildLock(dir string) (*os.File, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return root.OpenFile("children.lock", os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
}

// LockHardwareChildren takes a shared lock that a Terraform process can inherit.
func LockHardwareChildren(dir string) (*os.File, error) {
	lock, err := OpenHardwareChildLock(dir)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		return nil, errors.Join(fmt.Errorf("lock for the hardware children: %w", err), lock.Close())
	}
	return lock, nil
}
