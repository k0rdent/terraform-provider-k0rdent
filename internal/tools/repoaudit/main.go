// Command repoaudit runs the pinned repository security audits.
package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const (
	secretsAudit      = "secrets"
	workflowAuditTool = "zizmor"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, out, errOut io.Writer) int {
	if len(args) == 0 || (args[0] != secretsAudit && args[0] != "workflows") {
		fmt.Fprintln(errOut, "usage: repoaudit workflows [options] | secrets [--staged | --range BASE..HEAD]")
		return 2
	}
	name, options := args[0], args[1:]
	sys := auditSystem{stdout: out, stderr: errOut}
	code, err := sys.run(name, options)
	if err != nil {
		label := name
		if name == "workflows" {
			label = workflowAuditTool
		}
		fmt.Fprintf(errOut, "%s: %v\n", label, err)
	}
	return code
}

type auditSystem struct {
	root, temp     string
	stdout, stderr io.Writer
}

func (a auditSystem) run(name string, args []string) (int, error) {
	var tool string
	failure := 1
	if name == secretsAudit {
		tool, failure = "gitleaks", 2
	} else {
		tool = workflowAuditTool
	}
	dir, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return failure, errors.New("not in a git repository")
	}
	a.root = strings.TrimRight(string(dir), "\n")
	a.temp, err = os.MkdirTemp("", "repoaudit.")
	if err != nil {
		return failure, err
	}
	defer os.RemoveAll(a.temp)
	binary, err := a.install(tool)
	if err != nil {
		return failure, err
	}
	if name == secretsAudit {
		return a.secrets(binary, args)
	}
	return a.command(binary, append(append([]string{"--strict-collection", "--no-progress"}, args...), ".")...)
}

func (a auditSystem) secrets(binary string, args []string) (int, error) {
	flags, err := a.secretArgs(args)
	if err != nil {
		return 2, err
	}
	code, err := a.command(binary, append(flags, "--config", filepath.Join(a.root, ".gitleaks.toml"), "--redact", "--no-banner", "--exit-code", "1")...)
	if err != nil {
		return 2, err
	}
	switch code {
	case 0:
		fmt.Fprintln(a.stdout, "secrets: no findings")
		return 0, nil
	case 1:
		return 1, errors.New("gitleaks found something. If it is a test value, add a narrow allowlist to .gitleaks.toml")
	default:
		return 2, fmt.Errorf("gitleaks failed with exit code %d", code)
	}
}

func (a auditSystem) secretArgs(args []string) ([]string, error) {
	if len(args) == 0 || args[0] == "" {
		tree := filepath.Join(a.temp, "tree")
		if code, err := a.command("git", "checkout-index", "--all", "--prefix="+tree+string(os.PathSeparator)); code != 0 || err != nil {
			return nil, errors.New("couldn't copy the tracked files")
		}
		return []string{"dir", tree}, nil
	}
	switch args[0] {
	case "--range":
		if len(args) < 2 || args[1] == "" {
			return nil, errors.New("--range needs A..B")
		}
		return []string{"git", "--log-opts=" + args[1], "."}, nil
	case "--staged":
		return []string{"git", "--pre-commit", "--staged", "."}, nil
	default:
		return nil, fmt.Errorf("unknown argument %s. See repoaudit secrets usage", args[0])
	}
}

func (a auditSystem) command(name string, args ...string) (int, error) {
	cmd := exec.Command(name, args...)
	cmd.Dir, cmd.Stdout, cmd.Stderr = a.root, a.stdout, a.stderr
	err := cmd.Run()
	var exited *exec.ExitError
	if errors.As(err, &exited) {
		return exited.ExitCode(), nil
	}
	if err != nil {
		return 1, err
	}
	return 0, nil
}
