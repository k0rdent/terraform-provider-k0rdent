package createrun

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"syscall"
)

// createRunHost identifies this boot of this machine and the PID namespace
// the CLI's PID belongs to, since containers sharing a cache volume each
// number processes from 1.
func createRunHost() (string, error) {
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return "", err
	}
	namespace, err := pidNamespace()
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s/pid:%d", strings.TrimSpace(string(boot)), namespace), nil
}

func pidNamespace() (uint64, error) {
	// The kernel follows this link to the namespace itself.
	info, err := os.Stat("/proc/self/ns/pid")
	if err != nil {
		return 0, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, errors.New("no inode for the PID namespace")
	}
	return stat.Ino, nil
}

// createRunProcessStart identifies a process on this boot. Containers that
// share a data directory can give two processes one PID and start tick, so the
// namespace is part of it.
func createRunProcessStart(pid int) (string, error) {
	proc, err := os.OpenRoot("/proc")
	if err != nil {
		return "", err
	}
	defer proc.Close()
	stat, err := proc.ReadFile(fmt.Sprintf("%d/stat", pid))
	if err != nil {
		return "", err
	}
	boot, err := proc.ReadFile("sys/kernel/random/boot_id")
	if err != nil {
		return "", err
	}
	// The executable name in field 2 can contain spaces and parentheses.
	line := string(stat)
	fields := strings.Fields(line[strings.LastIndexByte(line, ')')+1:])
	const startTime = 19 // /proc stat field 22, counting from field 3.
	if len(fields) <= startTime {
		return "", fmt.Errorf("missing start time for CLI process %d", pid)
	}
	if fields[0] == "Z" || fields[0] == "X" {
		return "", errCreateRunProcessExited
	}
	start := strings.TrimSpace(string(boot))
	// A sandbox can hide the namespace, and creates still work there.
	if namespace, err := pidNamespace(); err == nil {
		start = fmt.Sprintf("%s/pid:%d", start, namespace)
	}
	return start + "/" + fields[startTime], nil
}
