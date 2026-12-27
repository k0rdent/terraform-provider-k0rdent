package createrun

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// createRunHost identifies this boot of this machine. macOS has no PID
// namespaces.
func createRunHost() (string, error) {
	host, err := os.Hostname()
	if err != nil {
		return "", err
	}
	boot, err := unix.SysctlTimeval("kern.boottime")
	if err == nil {
		return fmt.Sprintf("%s/%d.%d", host, boot.Sec, boot.Usec), nil
	}
	// Some macOS sandboxes deny kern.boottime. PID 1 is launchd and
	// stays alive for the boot, so its start time also identifies the boot.
	start, startErr := createRunProcessStart(1)
	if startErr != nil || start == "0.0" {
		return "", err
	}
	return host + "/launchd/" + start, nil
}

func createRunProcessStart(pid int) (string, error) {
	process, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return "", err
	}
	const zombie = 5 // SZOMB in sys/proc.h.
	if process.Proc.P_stat == zombie {
		return "", errCreateRunProcessExited
	}
	start := process.Proc.P_starttime
	return fmt.Sprintf("%d.%d", start.Sec, start.Usec), nil
}
