// Package quiet runs a command whose failure is fine, the way the scripts
// wrote `cmd 2>/dev/null || true`.
package quiet

import "os/exec"

// Run is what name printed on stdout with args, in env and dir (this
// process's own when nil and ""), and whether it exited 0. A command that
// isn't there prints nothing and fails.
func Run(env []string, dir, name string, args ...string) (string, bool) {
	cmd := exec.Command(name, args...)
	cmd.Env, cmd.Dir = env, dir
	out, err := cmd.Output()
	return string(out), err == nil
}
