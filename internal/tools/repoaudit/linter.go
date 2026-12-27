package main

import (
	"debug/buildinfo"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/execpath"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/quiet"
)

func (a auditSystem) goLinter(args []string, tool string) (*exec.Cmd, error) {
	if len(args) != 1 {
		return nil, fmt.Errorf("%s needs a scanner executable", tool)
	}
	switch tool {
	case "terrafmt":
		binary, err := resolveGoLinter(args[0], "github.com/katbyte/terrafmt")
		if err != nil {
			return nil, err
		}
		// #nosec G204 G702 -- The executable is checked for the expected Go build package and runs only the fixed scanner arguments.
		return quiet.Command(nil, a.root, exec.Command(binary, "diff", "--check", "--quiet", "--verbose", "--uncoloured", "--fmtcompat", "--pattern", "*.go", ".")), nil
	case "tfproviderlint":
		binary, err := resolveGoLinter(args[0], "github.com/bflad/tfproviderlint/cmd/tfproviderlint")
		if err != nil {
			return nil, err
		}
		// #nosec G204 G702 -- The executable is checked for the expected Go build package and runs only the fixed scanner arguments.
		return quiet.Command(nil, a.root, exec.Command(binary, "-json", "./...")), nil
	default:
		return nil, errors.New("unknown Go linter")
	}
}

func (a auditSystem) tflintCommand(args []string, dir string) (*exec.Cmd, error) {
	if len(args) != 1 {
		return nil, errors.New("tflint needs a scanner executable")
	}
	binary, err := resolveGoLinter(args[0], "github.com/terraform-linters/tflint")
	if err != nil {
		return nil, err
	}
	config := filepath.Join(a.temp, "tflint.hcl")
	if err := os.WriteFile(config, []byte(`plugin "terraform" { enabled = true }`), 0o600); err != nil {
		return nil, err
	}
	env := append(os.Environ(), "TFLINT_LOG=info")
	// #nosec G204 G702 -- The executable is checked for the expected Go build package and uses fixed flags and the private config.
	return quiet.Command(env, dir, exec.Command(binary, "--recursive", "--format=json", "--config="+config)), nil
}

func resolveGoLinter(name, pkg string) (string, error) {
	path, err := execpath.Resolve(name)
	if err != nil {
		return "", err
	}
	if checkErr := execpath.CheckBuilt(path); checkErr != nil {
		return "", checkErr
	}
	built, err := buildinfo.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("identify %s: %w", pkg, err)
	}
	if built.Path != pkg {
		return "", fmt.Errorf("expected %s, got %s", pkg, built.Path)
	}
	return path, nil
}

func scannerOutput(output func() ([]byte, error), scanner string, issueCodes ...int) ([]byte, error) {
	raw, err := output()
	if err == nil {
		return raw, nil
	}
	if failure, ok := err.(*exec.ExitError); ok && slices.Contains(issueCodes, failure.ExitCode()) {
		return raw, nil
	}
	return nil, fmt.Errorf("run %s: %w", scanner, err)
}

func scanFiles(tree fs.FS, extensions ...string) ([]string, error) {
	var files []string
	err := fs.WalkDir(tree, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Type().IsRegular() && slices.Contains(extensions, filepath.Ext(name)) {
			files = append(files, name)
		}
		return nil
	})
	slices.Sort(files)
	return files, err
}
