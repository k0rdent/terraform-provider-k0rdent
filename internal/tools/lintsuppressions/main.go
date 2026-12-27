// Command lintsuppressions checks Go lint and gosec suppression directives.
package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	files, err := exec.Command("git", "ls-files", "-z", "--", "*.go").Output()
	if err != nil {
		return fmt.Errorf("list tracked sources: %w", err)
	}
	paths := strings.Split(strings.TrimRight(string(files), "\x00"), "\x00")
	source, err := inspectSource(os.DirFS("."), paths)
	if err != nil {
		return err
	}
	var problems []error
	for _, line := range source.nolint {
		problems = append(problems, fmt.Errorf("%s needs a reason after the lint suppression directive", line))
	}
	_, failures := checkGosecBudget(source.gosec, gosecBudget)
	for _, failure := range failures {
		problems = append(problems, errors.New(failure))
	}
	return errors.Join(problems...)
}
