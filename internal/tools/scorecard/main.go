// Command scorecard measures the provider's checked-in tests and CI controls.
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
)

type result struct {
	name     string
	points   int
	evidence string
	failures []string
}

func main() {
	nolintOnly := flag.Bool("nolint-only", false, "check Go lint reasons and the native gosec exception budget")
	enforce := flag.Bool("check", false, "fail if any scorecard check fails")
	flag.Parse()
	if err := run(*nolintOnly, *enforce); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(nolintOnly, enforce bool) error {
	files, err := exec.Command("git", "ls-files", "-z", "--", "*.go", "docs/*.md").Output()
	if err != nil {
		return fmt.Errorf("list tracked sources: %w", err)
	}
	paths := strings.Split(strings.TrimRight(string(files), "\x00"), "\x00")
	tree := os.DirFS(".")
	source, err := inspectSource(tree, paths)
	if err != nil {
		return err
	}
	if nolintOnly {
		return checkLintSuppressions(source)
	}
	tests, err := runRepoTests([]string{
		workflowPins, pipelineIndex, releaseConfig, releaseSign,
		buildScriptTest, fileCycleTest, cognitiveTest,
	})
	if err != nil {
		return err
	}
	checks, err := assess(tree, paths, source, tests)
	if err != nil {
		return err
	}
	score, total := printResults(checks)
	rows, ratchetErr := collectRatchets(tree, os.Getenv("SONAR_RESULT"), executeChecker, tests)
	printRatchets(os.Stdout, rows)
	if enforce {
		if score < total {
			return errors.Join(fmt.Errorf("provider quality scorecard failed at %d/%d", score, total), ratchetErr)
		}
		return ratchetErr
	}
	return nil
}

func checkLintSuppressions(source sourceEvidence) error {
	var lintErr, gosecErr error
	for _, line := range source.nolint {
		fmt.Printf("%s needs a reason after the lint suppression directive\n", line)
	}
	if len(source.nolint) > 0 {
		lintErr = fmt.Errorf("%d Go lint suppressions need a reason", len(source.nolint))
	} else {
		fmt.Printf("All %d Go lint suppressions give a reason.\n", source.suppressions)
	}

	rules, failures := checkGosecBudget(source.gosec, gosecBudget)
	for _, failure := range failures {
		fmt.Println(failure)
	}
	if len(failures) > 0 {
		gosecErr = fmt.Errorf("%d native gosec budget checks failed", len(failures))
	} else {
		fmt.Printf("Native gosec budget covers %d rule exceptions at %d approved sites.\n", rules, len(gosecBudget))
	}
	return errors.Join(lintErr, gosecErr)
}

func printResults(checks []result) (score, total int) {
	var details strings.Builder
	for _, check := range checks {
		total += check.points
		status := "FAIL"
		if len(check.failures) == 0 {
			score += check.points
			status = "PASS"
		}
		fmt.Fprintf(&details, "- %s %s (%d points). %s\n", status, check.name, check.points, check.evidence)
		slices.Sort(check.failures)
		for _, failure := range check.failures {
			fmt.Fprintf(&details, "  - %s\n", failure)
		}
	}
	fmt.Printf("## Provider quality scorecard\n\n**%d/%d**\n\n%s", score, total, details.String())
	return score, total
}
