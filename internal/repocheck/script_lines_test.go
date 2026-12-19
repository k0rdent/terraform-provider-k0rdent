package repocheck

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const maxBuildAndTestShellLines = 148

func TestBuildAndTestScriptsHaveNotGrown(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	// Testdata holds inputs and fixtures for tests. The budget covers
	// scripts that implement the build and test workflow.
	tracked := gitIn(t, root, "ls-files", "-z", "--", "*.sh", "*.bash", "*.py", ":(exclude,glob)**/testdata/**")
	shellLines := 0
	for _, name := range strings.Split(tracked, "\x00") {
		if name == "" || strings.HasPrefix(name, "examples/") {
			continue
		}
		if strings.HasSuffix(name, ".py") {
			t.Errorf("build and test tooling has a Python file: %s", name)
			continue
		}
		content, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			t.Fatal(err)
		}
		for line := range strings.SplitSeq(string(content), "\n") {
			line = strings.TrimSpace(line)
			if line != "" && !strings.HasPrefix(line, "#") {
				shellLines++
			}
		}
	}
	if shellLines != maxBuildAndTestShellLines {
		t.Errorf("build and test shell has %d nonblank, noncomment lines, ceiling %d", shellLines, maxBuildAndTestShellLines)
	}
}
