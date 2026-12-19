package main

import (
	"cmp"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

const releaseManifest = ".goreleaser.yaml"

type releasePlatform struct {
	OS   string `yaml:"goos"`
	Arch string `yaml:"goarch"`
}

type releaseTarget struct {
	releasePlatform
	flags []string
}

type releaseBuild struct {
	ID     string
	Env    []string
	GOOS   []string `yaml:"goos"`
	GOARCH []string `yaml:"goarch"`
	Ignore []releasePlatform
	Flags  []string
	Tags   []string
}

func providerReleaseTargets(dir string) ([]releaseTarget, error) {
	raw, err := fs.ReadFile(os.DirFS(dir), releaseManifest)
	if err != nil {
		return nil, fmt.Errorf("read release build matrix: %w", err)
	}
	var manifest struct{ Builds []releaseBuild }
	if err := yaml.Unmarshal(raw, &manifest); err != nil {
		return nil, fmt.Errorf("parse %s: %w", releaseManifest, err)
	}
	var targets []releaseTarget
	for _, build := range manifest.Builds {
		if len(build.GOOS) == 0 || len(build.GOARCH) == 0 || build.cgoSetting() != "0" {
			return nil, fmt.Errorf("%s build %q requires explicit goos, goarch, and CGO_ENABLED=0", releaseManifest, build.ID)
		}
		flags, flagErr := build.buildFlags()
		if flagErr != nil {
			return nil, fmt.Errorf("%s build %q: %w", releaseManifest, build.ID, flagErr)
		}
		targets = append(targets, build.targets(flags)...)
	}
	if len(targets) == 0 {
		return nil, fmt.Errorf("no targets in %s release build matrix", releaseManifest)
	}
	slices.SortFunc(targets, compareReleaseTargets)
	return slices.CompactFunc(targets, func(a, b releaseTarget) bool { return compareReleaseTargets(a, b) == 0 }), nil
}

func compareReleaseTargets(a, b releaseTarget) int {
	return cmp.Or(cmp.Compare(a.OS, b.OS), cmp.Compare(a.Arch, b.Arch), slices.Compare(a.flags, b.flags))
}

func (build releaseBuild) buildFlags() ([]string, error) {
	flags := slices.Clone(build.Flags)
	if len(build.Tags) > 0 {
		// GoReleaser appends the tags flag after flags. Go uses the last one.
		flags = append(flags, "-tags="+strings.Join(build.Tags, ","))
	}
	for _, arg := range flags {
		if strings.Contains(arg, "{{") {
			return nil, fmt.Errorf("cannot analyze a templated build argument %q", arg)
		}
	}
	return flags, nil
}

func (build releaseBuild) cgoSetting() string {
	var setting string
	for _, env := range build.Env {
		if value, ok := strings.CutPrefix(env, "CGO_ENABLED="); ok {
			setting = value
		}
	}
	return setting
}

func (build releaseBuild) targets(flags []string) []releaseTarget {
	var targets []releaseTarget
	for _, goos := range build.GOOS {
		for _, goarch := range build.GOARCH {
			platform := releasePlatform{goos, goarch}
			if !slices.Contains(build.Ignore, platform) {
				targets = append(targets, releaseTarget{platform, flags})
			}
		}
	}
	return targets
}

func (target releaseTarget) environment() []string {
	return append(os.Environ(), "CGO_ENABLED=0", "GOOS="+target.OS, "GOARCH="+target.Arch)
}
