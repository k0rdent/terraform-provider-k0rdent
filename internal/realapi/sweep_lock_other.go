//go:build aix || solaris

package realapi

import (
	"os"
	"runtime"
)

// lockSweepFile refuses to lock on systems without flock. A lock obtained with
// fcntl can't exclude a second writer in the same process, so hardware runs are
// disabled on these systems.
func lockSweepFile(*os.File) error {
	return fail("the sweep's list can't be locked on %s", runtime.GOOS)
}

func openHardwareLockFile(string) (*os.File, error) {
	return nil, fail("hardware runs can't take a lock on %s", runtime.GOOS)
}
