package main

import (
	"io/fs"
	"slices"
	"strings"
)

const linterConfigPath = ".golangci.yml"

type configuredTools struct {
	Enable  []string `yaml:"enable"`
	Disable []string `yaml:"disable"`
}

type linterConfig struct {
	Version    string          `yaml:"version"`
	Linters    configuredTools `yaml:"linters"`
	Formatters configuredTools `yaml:"formatters"`
}

func (cfg configuredTools) enables(accept func(string) bool) bool {
	return slices.ContainsFunc(cfg.Enable, func(name string) bool {
		return accept(name) && !slices.Contains(cfg.Disable, name)
	})
}

func (ci workflow) goQualityFailures(tree fs.FS, run runChecker) []string {
	var cfg linterConfig
	err := readYAML(tree, linterConfigPath, &cfg)
	active := err == nil && cfg.Version == "2" && ci.hasLintAction()

	var failures []string
	if !active || !cfg.Linters.enables(func(name string) bool { return name != "" && name != "govet" }) {
		failures = append(failures, "CI must run the required golangci-lint v2 action with a configured Go linter beyond go vet")
	}
	formatsInLint := active && cfg.Formatters.enables(func(name string) bool { return name != "" })
	if !formatsInLint && !ci.hasFormatCheck(run) {
		failures = append(failures, "CI must enforce Go formatting through make fmt-check or the configured golangci-lint v2 formatter")
	}
	return failures
}

func (ci workflow) hasLintAction() bool {
	lint := ci.Jobs["lint"]
	return lint.runsWhenSelected("lint") && slices.ContainsFunc(lint.Steps, func(step workflowStep) bool {
		return step.required() && strings.HasPrefix(step.Uses, "golangci/golangci-lint-action@") &&
			strings.HasPrefix(step.With.Version, "v2.")
	})
}

func (ci workflow) hasFormatCheck(run runChecker) bool {
	if !ci.hasCommand("build", "make fmt-check") {
		return false
	}
	recipe, err := run("make", "--no-print-directory", "-n", "fmt-check")
	return err == nil && strings.Contains(recipe, "gofmt -l ") && strings.Contains(recipe, "exit 1")
}

func raceTestFailures(run runChecker) []string {
	recipe, err := run("make", "--no-print-directory", "-n", "test-unit")
	if err == nil {
		for line := range strings.SplitSeq(recipe, "\n") {
			args := strings.Fields(line)
			if len(args) > 2 && args[0] == "go" && args[1] == "test" &&
				(slices.Contains(args[2:], "-race") || slices.Contains(args[2:], "-race=true")) &&
				!slices.Contains(args[2:], "-race=false") && slices.Contains(args[2:], "./...") {
				return nil
			}
		}
	}
	return []string{"make test-unit must run go test with the race detector across ./..."}
}
