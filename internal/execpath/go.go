package execpath

import (
	"fmt"
	"path/filepath"
	"regexp"
)

// GoBuild describes a single program or test binary to build.
type GoBuild struct {
	Package, Output      string
	MainVersion          string
	TestBinary, ReadOnly bool
	NoVCS                bool
}

var (
	goBuildPackage = regexp.MustCompile(`^(\.|\./[a-zA-Z0-9_./-]+|[a-zA-Z0-9_][a-zA-Z0-9_./-]*)$`)
	goMainVersion  = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9.+_-]*$`)
)

// Args validates the build inputs and returns arguments for the Go toolchain.
func (b GoBuild) Args() ([]string, error) {
	if !goBuildPackage.MatchString(b.Package) {
		return nil, fmt.Errorf("invalid Go build package %q", b.Package)
	}
	output, err := filepath.Abs(b.Output)
	if b.Output == "" || err != nil {
		return nil, fmt.Errorf("invalid Go build output %q", b.Output)
	}
	args := []string{"build"}
	if b.TestBinary {
		args = []string{"test", "-c"}
	}
	if b.ReadOnly {
		args = append(args, "-mod=readonly", "-trimpath")
	}
	if b.NoVCS {
		args = append(args, "-buildvcs=false")
	}
	if b.MainVersion != "" {
		if !goMainVersion.MatchString(b.MainVersion) {
			return nil, fmt.Errorf("invalid Go build version %q", b.MainVersion)
		}
		args = append(args, "-ldflags", "-X main.version="+b.MainVersion)
	}
	return append(args, "-o", output, b.Package), nil
}
