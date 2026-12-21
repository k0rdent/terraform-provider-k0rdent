package execpath

import (
	"fmt"
	"os"
	"runtime"
)

// TerraformCLI retains the executable selected by a harness at startup. The
// caller supplies the trusted local tool installation or an explicit override.
type TerraformCLI struct {
	path string
	file os.FileInfo
}

func PinTerraformCLI(name string) (TerraformCLI, error) {
	if name == "" {
		return TerraformCLI{}, fmt.Errorf("missing Terraform CLI")
	}
	path, err := Resolve(name)
	if err != nil {
		return TerraformCLI{}, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return TerraformCLI{}, err
	}
	if !info.Mode().IsRegular() || terraformModeUnsafe(info.Mode()) {
		return TerraformCLI{}, fmt.Errorf("terraform CLI %s must be a regular file writable only by its owner", path)
	}
	return TerraformCLI{path: path, file: info}, nil
}

func (c TerraformCLI) Path() string { return c.path }

func (c TerraformCLI) Check() error {
	if c.file == nil {
		return fmt.Errorf("terraform CLI was not selected")
	}
	info, err := os.Stat(c.path)
	if err != nil {
		return err
	}
	contentChanged := info.Size() != c.file.Size() || !info.ModTime().Equal(c.file.ModTime())
	if !c.matchesExecutable(info) || contentChanged {
		return fmt.Errorf("terraform CLI %s changed after selection", c.path)
	}
	return nil
}

func (c TerraformCLI) matchesExecutable(info os.FileInfo) bool {
	return os.SameFile(c.file, info) && info.Mode().IsRegular() && !terraformModeUnsafe(info.Mode())
}

func terraformModeUnsafe(mode os.FileMode) bool {
	return runtime.GOOS != "windows" && (mode.Perm()&0o022 != 0 || mode.Perm()&0o111 == 0)
}
