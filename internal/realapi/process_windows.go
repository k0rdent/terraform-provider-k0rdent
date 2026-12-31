//go:build windows

package realapi

import (
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"
	"unsafe"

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
	flags := uint32(windows.LOCKFILE_EXCLUSIVE_LOCK | windows.LOCKFILE_FAIL_IMMEDIATELY)
	deadline := time.Now().Add(5 * time.Second)
	for {
		err := windows.LockFileEx(windows.Handle(f.Fd()), flags, 0, 1, 0, &offset)
		if err != windows.ERROR_LOCK_VIOLATION {
			return err
		}
		left := time.Until(deadline)
		if left <= 0 {
			return fmt.Errorf("waiting for the sweep list lock: %w", os.ErrDeadlineExceeded)
		}
		time.Sleep(min(left, 10*time.Millisecond))
	}
}

func openHardwareLockFile(path string) (*os.File, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	// Deny sharing until the last handle closes, including an inherited handle.
	security := windows.SecurityAttributes{InheritHandle: 1}
	security.Length = uint32(unsafe.Sizeof(security))
	handle, err := windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, &security,
		windows.OPEN_ALWAYS, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err == windows.ERROR_SHARING_VIOLATION {
		return nil, errHardwareLocked
	}
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(handle), path), nil
}

func inheritHardwareLock(cmd *exec.Cmd, lock *os.File) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = new(syscall.SysProcAttr)
	}
	cmd.SysProcAttr.AdditionalInheritedHandles = append(cmd.SysProcAttr.AdditionalInheritedHandles, syscall.Handle(lock.Fd()))
}
