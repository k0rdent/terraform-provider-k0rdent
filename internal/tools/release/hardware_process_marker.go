//go:build linux || darwin

package main

import (
	"fmt"
	"os"
	"os/exec"
	"syscall"
)

func hardwareChildMarker(lock *os.File) (string, error) {
	var stat syscall.Stat_t
	if err := syscall.Fstat(int(lock.Fd()), &stat); err != nil {
		return "", err
	}
	return fmt.Sprintf("K0RDENT_RELEASE_CHILD=%d:%d", stat.Dev, stat.Ino), nil
}

func markHardwareChild(cmd *exec.Cmd, lock *os.File) error {
	marker, err := hardwareChildMarker(lock)
	if err == nil {
		cmd.Env = append(cmd.Environ(), marker)
	}
	return err
}
