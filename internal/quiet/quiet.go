package quiet

import (
	"os/exec"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/execpath"
)

func Run(env []string, dir string, cmd *exec.Cmd) (string, bool) {
	out, err := Command(env, dir, cmd).Output()
	return string(out), err == nil
}

func Command(env []string, dir string, cmd *exec.Cmd) *exec.Cmd {
	if cmd.Err == nil {
		cmd.Err = execpath.Pin(cmd)
	}
	cmd.Env, cmd.Dir = env, dir
	return cmd
}
