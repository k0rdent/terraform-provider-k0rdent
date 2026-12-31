package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

func hardwareGroupBirth(group int) (string, error) {
	boot, err := unix.Sysctl("kern.bootsessionuuid")
	if err != nil {
		return "", err
	}
	return darwinHardwareProcessBirth(group, boot)
}

func darwinHardwareProcessBirth(pid int, boot string) (string, error) {
	info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return "", err
	}
	start := info.Proc.P_starttime
	return fmt.Sprintf("%s:%d.%06d", boot, start.Sec, start.Usec), nil
}

func hardwareGroupMatches(group int, birth string) bool {
	boot, err := unix.Sysctl("kern.bootsessionuuid")
	if err != nil {
		return true
	}
	previousBoot, _, _ := strings.Cut(birth, ":")
	if previousBoot != boot {
		return false
	}
	// The kernel can still have members of the group after its leader exits.
	current, err := darwinHardwareProcessBirth(group, boot)
	return err != nil || current == birth
}

func detachedHardwareChildPID(lock *os.File) (int, error) {
	marker, err := hardwareChildMarker(lock)
	if err != nil {
		return 0, err
	}
	processes, err := unix.SysctlKinfoProcSlice("kern.proc.uid", os.Geteuid())
	if err != nil {
		return 0, err
	}
	for _, process := range processes {
		pid := int(process.Proc.P_pid)
		args, err := unix.SysctlRaw("kern.procargs2", pid)
		if err == nil && darwinHardwareEnvironmentHas(args, marker) {
			return pid, nil
		}
	}
	return 0, nil
}

// kern.procargs2 returns argc, the executable path, NUL padding, argv, and
// then the environment. A marker passed as an argument doesn't count.
func darwinHardwareEnvironmentHas(args []byte, marker string) bool {
	if len(args) < 4 {
		return false
	}
	argc := binary.NativeEndian.Uint32(args)
	_, rest, _ := bytes.Cut(args[4:], []byte{0})
	rest = bytes.TrimLeft(rest, "\x00")
	for range argc {
		_, tail, ok := bytes.Cut(rest, []byte{0})
		if !ok {
			return false
		}
		rest = tail
	}
	for entry := range bytes.SplitSeq(rest, []byte{0}) {
		if len(entry) == 0 {
			break
		}
		if string(entry) == marker {
			return true
		}
	}
	return false
}
