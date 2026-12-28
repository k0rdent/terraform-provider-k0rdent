//go:build unix && !aix && !solaris

package realapi

import (
	"os"
	"syscall"
)

// lockSweepFile waits without a limit, since a holder only writes one line.
func lockSweepFile(f *os.File) error {
	fd := int(f.Fd())
	for {
		err := syscall.Flock(fd, syscall.LOCK_EX)
		if err != syscall.EINTR {
			return err
		}
	}
}
