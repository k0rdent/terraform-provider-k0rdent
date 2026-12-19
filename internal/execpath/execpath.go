// Package execpath resolves the executables selected by developer and release tools.
package execpath

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

// Resolve applies the same executable search as os/exec and pins the result
// before the caller sets a child working directory.
func Resolve(name string) (string, error) {
	path, err := exec.LookPath(name)
	if err != nil {
		return "", err
	}
	return absoluteFile(path)
}

// Pin validates and makes absolute the path already selected by exec.Command.
// It keeps the original name in argv[0] and never repeats the PATH lookup.
func Pin(cmd *exec.Cmd) error {
	if cmd.Err != nil {
		return cmd.Err
	}
	path, err := absoluteFile(cmd.Path)
	if err == nil {
		cmd.Path = path
	}
	return err
}

// CheckBuilt checks the absolute path, file type and modes of a built tool.
// The build or install caller establishes which program produced the file.
func CheckBuilt(path string) error {
	if !filepath.IsAbs(path) {
		return fmt.Errorf("built executable %q requires an absolute path", path)
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 || info.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("built executable %s must be a regular executable file writable only by its owner", path)
	}
	return nil
}

func absoluteFile(path string) (string, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular executable file", path)
	}
	return path, nil
}
