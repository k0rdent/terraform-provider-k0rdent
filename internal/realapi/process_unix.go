//go:build unix

package realapi

import (
	"os"
	"os/exec"
	"syscall"
)

func checkDirectoryOwnership(dir string, st os.FileInfo) error {
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok || int(sys.Uid) != os.Getuid() {
		return fail("%s belongs to another user. Refusing to use it as a private directory; point at another path", dir)
	}
	return nil
}

func setProcessGroup(cmd *exec.Cmd, ownGroup bool) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: ownGroup}
}

func inheritHardwareLock(cmd *exec.Cmd, lock *os.File) {
	cmd.ExtraFiles = append(cmd.ExtraFiles, lock)
}

// killProcess stops the command. If the command has its own process group, it
// also stops processes in that group.
func killProcess(cmd *exec.Cmd) error {
	if cmd.SysProcAttr != nil && cmd.SysProcAttr.Setpgid {
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	return cmd.Process.Kill()
}
