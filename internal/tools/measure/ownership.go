package main

import (
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"unicode"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/execpath"
)

const (
	provider     = "provider"
	sdk          = "sdk"
	generated    = "generated-client"
	binaryBucket = provider + "+" + sdk + "+" + generated
	// The SDK with the generated client it is built on, reported next to the SDK alone.
	sdkWithGenerated = sdk + "+" + generated
)

var buckets = []string{provider, sdk, generated, "fake-api", "docs", "test-harness", "dev-tools", "meta"}

type ownershipRule struct{ bucket, pattern string }

func readRules(products []byte) ([]ownershipRule, error) {
	var rules []ownershipRule
	for i, line := range strings.Split(string(products), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		sep := strings.IndexFunc(line, unicode.IsSpace)
		if sep < 0 || !slices.Contains(buckets, line[:sep]) {
			return nil, fmt.Errorf("products line %d: expected a known bucket and a git glob", i+1)
		}
		rules = append(rules, ownershipRule{line[:sep], strings.TrimSpace(line[sep:])})
	}
	return rules, nil
}

func ownership(dir string, products []byte) (map[string]string, error) {
	rules, err := readRules(products)
	if err != nil {
		return nil, err
	}
	tracked, err := gitOutput(dir, exec.Command("git", "ls-files", "-z", "--cached"))
	if err != nil {
		return nil, err
	}
	owners := make(map[string]string)
	for _, rule := range rules {
		// #nosec G204 -- gitOutput checks the listing operation and pins the selected Git path to an absolute regular file. The configured pattern is one top-level glob pathspec after --.
		matches, err := gitOutput(dir, exec.Command("git", "ls-files", "-z", "--cached", "--", ":(top,glob)"+rule.pattern))
		if err != nil {
			return nil, err
		}
		for name := range nulPaths(matches) {
			if _, claimed := owners[name]; name != "" && !claimed {
				owners[name] = rule.bucket
			}
		}
	}
	var unowned []string
	for name := range nulPaths(tracked) {
		if _, ok := owners[name]; name != "" && !ok {
			unowned = append(unowned, name)
		}
	}
	if len(unowned) != 0 {
		return nil, fmt.Errorf("unowned tracked files:\n%s", strings.Join(unowned, "\n"))
	}
	return owners, nil
}

func nulPaths(raw []byte) func(func(string) bool) {
	return strings.SplitSeq(strings.TrimSuffix(string(raw), "\x00"), "\x00")
}

func gitOutput(dir string, cmd *exec.Cmd) ([]byte, error) {
	if err := execpath.CheckGitOperation(cmd.Args[1:]); err != nil {
		return nil, err
	}
	if err := execpath.Pin(cmd); err != nil {
		return nil, err
	}
	cmd.Dir = dir
	cmd.Env = append(cmd.Environ(), "GIT_LITERAL_PATHSPECS=0", "GIT_GLOB_PATHSPECS=0", "GIT_NOGLOB_PATHSPECS=0", "GIT_ICASE_PATHSPECS=0")
	out, err := cmd.Output()
	if exit, ok := err.(*exec.ExitError); ok {
		return nil, fmt.Errorf("git %s: %w: %s", cmd.Args[1], err, strings.TrimSpace(string(exit.Stderr)))
	}
	return out, err
}
