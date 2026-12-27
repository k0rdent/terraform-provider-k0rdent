package quiet

import "os/exec"

func Run(env []string, dir, name string, args ...string) (string, bool) {
	cmd := exec.Command(name, args...)
	cmd.Env, cmd.Dir = env, dir
	out, err := cmd.Output()
	return string(out), err == nil
}
