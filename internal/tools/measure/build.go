package main

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os/exec"

	"path/filepath"
	"slices"
	"strings"
)

type listedPackage struct {
	Dir                               string
	Module                            *struct{ Main bool }
	GoFiles, CgoFiles, IgnoredGoFiles []string
}

func linkedPackages(dir, version string) (map[string][]string, error) {
	cmd := configureGo(exec.Command("go", "list", "-deps", "-json", "."), dir, version)
	targetLinux(cmd)
	raw, err := output(cmd, 0)
	if err != nil {
		return nil, err
	}
	packages := make(map[string][]string)
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	for {
		var pkg listedPackage
		switch err := decoder.Decode(&pkg); err {
		case io.EOF:
			return packages, nil
		case nil:
		default:
			return nil, err
		}
		if pkg.Module == nil || !pkg.Module.Main {
			continue
		}
		rel, err := filepath.Rel(dir, pkg.Dir)
		if err != nil {
			return nil, err
		}
		packages[filepath.ToSlash(rel)] = slices.Concat(pkg.GoFiles, pkg.CgoFiles, pkg.IgnoredGoFiles)
	}
}

func checkBuild(dir, version string, owners map[string]string) error {
	packages, err := linkedPackages(dir, version)
	if err != nil {
		return fmt.Errorf("list provider dependencies: %w", err)
	}
	offenders := buildOwnershipOffenders(packages, owners)
	if len(offenders) == 0 {
		return nil
	}
	names := slices.Sorted(maps.Keys(offenders))
	var details []string
	for _, name := range names {
		details = append(details, name+": "+offenders[name])
	}
	return fmt.Errorf("provider build ownership:\n%s", strings.Join(details, "\n"))
}

func buildOwnershipOffenders(packages map[string][]string, owners map[string]string) map[string]string {
	offenders := make(map[string]string)
	for pkg, files := range packages {
		for _, file := range files {
			if name := filepath.ToSlash(filepath.Join(pkg, file)); nonTestGo(name) && !binaryOwner(owners[name]) {
				offenders[name] = "linked package, unexpected bucket " + ownerLabel(owners[name])
			}
		}
	}
	for name, bucket := range owners {
		if !nonTestGo(name) {
			continue
		}
		_, linked := packages[filepath.ToSlash(filepath.Dir(name))]
		switch {
		case linked && !binaryOwner(bucket):
			offenders[name] = "linked package, unexpected bucket " + bucket
		case !linked && bucket == provider:
			offenders[name] = bucket + " file outside linked packages"
		}
	}
	return offenders
}

func nonTestGo(name string) bool {
	return strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go")
}

func binaryOwner(bucket string) bool {
	return bucket == provider || bucket == sdk || bucket == generated
}

func ownerLabel(bucket string) string {
	if bucket == "" {
		return "(untracked)"
	}
	return bucket
}
