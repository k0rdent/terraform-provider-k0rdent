//go:build windows

package realapi

import (
	"os"
	"os/exec"
)

func checkDirectoryOwnership(dir string, _ os.FileInfo) error {
	return fail("private directory ownership checks are not supported on Windows: %s", dir)
}

func setProcessGroup(_ *exec.Cmd, _ bool) {
	// Windows has no POSIX process-group ID to set.
}
