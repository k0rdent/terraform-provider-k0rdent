//go:build windows

package realapi

import (
	"os"
	"os/exec"

	"golang.org/x/sys/windows"
)

func checkDirectoryOwnership(dir string, _ os.FileInfo) error {
	return fail("private directory ownership checks are not supported on Windows: %s", dir)
}

func setProcessGroup(_ *exec.Cmd, _ bool) {
	// Windows has no POSIX process-group ID to set.
}

func killProcess(cmd *exec.Cmd) error { return cmd.Process.Kill() }

func lockSweepFile(f *os.File) error {
	// A byte past the file contents keeps the mandatory lock off the records.
	offset := windows.Overlapped{OffsetHigh: 1 << 30}
	return windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, &offset)
}
