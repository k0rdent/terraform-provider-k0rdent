package provider

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// The same PlanResourceChange RPC also runs during apply, where skipping a
// lookup can invalidate a saved plan. Only limit sign-in when the parent
// explicitly asked for a standalone plan.
func parentRunsPlan() bool {
	executable, args := parentCLI()
	return isStandalonePlan(executable, args)
}

func parentRunsFullDestroy() bool {
	executable, cmdline := parentCLI()
	if os.Getenv("TF_CLI_ARGS") != "" || os.Getenv("TF_CLI_ARGS_destroy") != "" {
		return false
	}
	args := terraformCLIArgs(executable, cmdline)
	if len(args) == 0 || args[0] != "destroy" {
		return false
	}
	for _, arg := range args[1:] {
		switch arg {
		case "-auto-approve", "-input=false", "-no-color", "-json":
		default:
			return false
		}
	}
	return true
}

func parentCLI() (executable, cmdline string) {
	if runtime.GOOS != "linux" {
		return "", ""
	}
	dir := fmt.Sprintf("/proc/%d", os.Getppid())
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", ""
	}
	defer root.Close()
	exe, err := root.Readlink("exe")
	if err != nil {
		return "", ""
	}
	args, err := root.ReadFile("cmdline")
	if err != nil {
		return "", ""
	}
	return filepath.Base(exe), string(args)
}

func isStandalonePlan(executable, cmdline string) bool {
	args := terraformCLIArgs(executable, cmdline)
	return len(args) > 0 && args[0] == "plan"
}

func terraformCLIArgs(executable, cmdline string) []string {
	if executable != "terraform" && executable != "tofu" || !strings.HasSuffix(cmdline, "\x00") {
		return nil
	}
	args := strings.Split(strings.TrimSuffix(cmdline, "\x00"), "\x00")[1:]
	if len(args) > 0 && strings.HasPrefix(args[0], "-chdir=") {
		args = args[1:]
	}
	return args
}
