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
