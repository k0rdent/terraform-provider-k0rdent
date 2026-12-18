package quiet

import "os/exec"

func Run(env []string, dir, name string, args ...string) (string, bool) {
	out, err := Command(env, dir, name, args...).Output()
	return string(out), err == nil
}

func Command(env []string, dir, name string, args ...string) *exec.Cmd {
	cmd := exec.Command(name, args...)
	cmd.Env, cmd.Dir = env, dir
	return cmd
}

func RunCombined(env []string, dir, name string, args ...string) (string, bool) {
	out, err := Command(env, dir, name, args...).CombinedOutput()
	return string(out), err == nil
}
