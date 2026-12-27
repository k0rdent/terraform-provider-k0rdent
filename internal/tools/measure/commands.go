package main

import (
	"fmt"
	"os/exec"
	"runtime"
	"slices"
	"strings"

	"golang.org/x/mod/semver"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/execpath"
)

func goEnvironment(inherited []string, version string) []string {
	return append(inherited, "GOTOOLCHAIN="+version, "GOENV=off", "GOWORK=off", "GOFLAGS=-mod=readonly", "GOPACKAGESDRIVER=off",
		"GOOS="+runtime.GOOS, "GOARCH="+runtime.GOARCH, "CGO_ENABLED=0")
}

func configureGo(cmd *exec.Cmd, dir, version string) *exec.Cmd {
	if cmd.Err == nil {
		cmd.Err = execpath.Pin(cmd)
	}
	cmd.Dir = dir
	cmd.Env = goEnvironment(cmd.Environ(), version)
	return cmd
}

func measureBuild(dir, version, pkg, binary string) (*exec.Cmd, error) {
	args, err := (execpath.GoBuild{Package: pkg, Output: binary, ReadOnly: true, NoVCS: true}).Args()
	if err != nil {
		return nil, err
	}
	// #nosec G204 -- GoBuild.Args checks package syntax and makes the output path absolute. configureGo pins the selected Go path to a regular file.
	return configureGo(exec.Command("go", args...), dir, version), nil
}

func installPackage(pkg, version string) (string, error) {
	switch pkg {
	case lintPackage, vulnPackage:
	default:
		return "", fmt.Errorf("unknown Go install package %q", pkg)
	}
	core, _, _ := strings.Cut(version, "-")
	core, _, _ = strings.Cut(core, "+")
	if !semver.IsValid(version) || strings.Count(core, ".") != 2 {
		return "", fmt.Errorf("invalid semantic version %q for %s", version, pkg)
	}
	return pkg + "@" + version, nil
}

func targetLinux(cmd *exec.Cmd) {
	cmd.Env = append(cmd.Environ(), "GOOS=linux", "GOARCH=amd64", "GOAMD64=v1")
}

func output(cmd *exec.Cmd, accepted ...int) ([]byte, error) {
	raw, err := cmd.Output()
	if exit, ok := err.(*exec.ExitError); ok {
		if slices.Contains(accepted, exit.ExitCode()) {
			return raw, nil
		}
		return nil, fmt.Errorf("%s: %w: %s", cmd.Args[0], err, strings.TrimSpace(string(exit.Stderr)))
	}
	return raw, err
}
