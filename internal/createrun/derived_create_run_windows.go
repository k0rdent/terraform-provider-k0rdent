package createrun

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

func createRunProcessStart(pid int) (string, error) {
	pid64 := int64(pid)
	if pid64 < 1 || pid64 > math.MaxUint32 {
		return "", fmt.Errorf("invalid CLI process ID %d", pid)
	}
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid64))
	if err != nil {
		return "", err
	}
	defer windows.CloseHandle(process)
	var start, exit, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(process, &start, &exit, &kernel, &user); err != nil {
		return "", err
	}
	return strconv.FormatInt(start.Nanoseconds(), 10), nil
}

// Use the Windows installation identity so cleanup still works after a
// reboot. Hash it before using it in an owner record or directory name.
var createRunHost = sync.OnceValues(func() (string, error) {
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, `SOFTWARE\Microsoft\Cryptography`, registry.QUERY_VALUE|registry.WOW64_64KEY)
	if err != nil {
		return "", fmt.Errorf("cannot open the Windows machine identity registry key (%w)", err)
	}
	defer key.Close()
	guid, _, err := key.GetStringValue("MachineGuid")
	if err != nil {
		return "", fmt.Errorf("cannot read MachineGuid from the Windows registry (%w)", err)
	}
	guid = strings.ToLower(strings.TrimSpace(guid))
	if guid == "" {
		return "", errors.New("MachineGuid is empty in the Windows registry")
	}
	return fmt.Sprintf("windows-%x", sha256.Sum256([]byte(guid))), nil
})

// createRunProcessGone reports whether the CLI process that owned a run has
// exited, either with no process left at its PID or with another in its place.
func createRunProcessGone(pid int, start string) bool {
	current, err := createRunProcessStart(pid)
	if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
		return true
	}
	return err == nil && current != start
}

// lockCreateFile waits for the exclusive lock.
func lockCreateFile(file *os.File) error {
	return lockCreateFileEx(file, windows.LOCKFILE_EXCLUSIVE_LOCK)
}

// tryLockCreateFile takes the exclusive lock only if it's free.
func tryLockCreateFile(file *os.File) (bool, error) {
	err := lockCreateFileEx(file, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY)
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return false, nil
	}
	return err == nil, err
}

// createFileLocked reports whether another handle holds the exclusive lock.
// Without LOCKFILE_EXCLUSIVE_LOCK, LockFileEx takes a shared lock, which lets
// any number of checks pass at once.
func createFileLocked(file *os.File) (bool, error) {
	err := lockCreateFileEx(file, windows.LOCKFILE_FAIL_IMMEDIATELY)
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return true, nil
	}
	return false, err
}

func lockCreateFileEx(file *os.File, flags uint32) error {
	return windows.LockFileEx(windows.Handle(file.Fd()), flags, 0, 1, 0, &windows.Overlapped{})
}
