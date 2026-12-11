package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/cliout"
)

const goldenDir = "internal/acceptance/testdata/lifecycle/"

func main() {
	os.Exit(run("", os.Args[1:], os.Stdout, os.Stderr))
}

func run(dir string, args []string, stdout, stderr io.Writer) int {
	out, errOut := cliout.New(stdout), cliout.New(stderr)
	if len(args) != 1 || args[0] == "" {
		errOut.Println("usage: goldencommits <base>..<head>")
		return 2
	}
	result, err := inspect(dir, args[0], out, errOut)
	if err != nil {
		errOut.Printf("golden commits: %v\n", err)
		return 2
	}
	return result
}

func inspect(dir, revisions string, out, errOut *cliout.Writer) (int, error) {
	list, err := git(dir, "rev-list", "--end-of-options", revisions)
	if err != nil {
		return 2, err
	}
	commits := strings.Fields(list)
	if len(commits) > 0 {
		checkout, err := isPullRequestCheckoutMerge(dir, commits[0])
		if err != nil {
			return 2, err
		}
		if checkout {
			commits = commits[1:]
		}
	}
	bad := 0
	for _, commit := range commits {
		mixed, err := reportCommit(dir, commit, errOut)
		if err != nil {
			return 2, err
		}
		if mixed {
			bad++
		}
	}
	if bad > 0 {
		errOut.Printf("golden commits: %d of %d commits change a lifecycle golden and a non-test Go file together.\n", bad, len(commits))
		errOut.Println("Move the golden change into a commit of its own.")
		return 1, errOut.Err()
	}
	out.Printf("golden commits: none of %d commits in %s mixes a lifecycle golden with a non-test Go file\n", len(commits), revisions)
	return 0, out.Err()
}

func isPullRequestCheckoutMerge(dir, commit string) (bool, error) {
	if os.Getenv("GITHUB_EVENT_NAME") != "pull_request" || os.Getenv("GITHUB_SHA") != commit {
		return false, nil
	}
	parents, err := commitParents(dir, commit)
	if err != nil {
		return false, err
	}
	return len(parents) > 1, nil
}

func commitParents(dir, commit string) ([]string, error) {
	line, err := git(dir, "rev-list", "--parents", "-n", "1", commit)
	_, parents, _ := strings.Cut(line, " ")
	return strings.Fields(parents), err
}

func reportCommit(dir, commit string, out *cliout.Writer) (bool, error) {
	parents, err := commitParents(dir, commit)
	if err != nil {
		return false, err
	}
	args := []string{"diff-tree", "--no-commit-id", "--name-only", "-r", "-z"}
	switch len(parents) {
	case 2:
		merged, mergeErr := git(dir, "merge-tree", "--write-tree", "--no-messages", parents[0], parents[1])
		if mergeErr != nil && strings.TrimSpace(merged) == "" {
			return false, mergeErr
		}
		args = append(args, strings.Fields(merged)[0], commit)
	case 1:
		args = append(args, commit)
	case 0:
		args = append(args, "--root", commit)
	default:
		args = append(args, "--cc", commit)
	}
	files, err := git(dir, args...)
	if err != nil {
		return false, err
	}
	goldens, code := splitFiles(files)
	if len(goldens) == 0 || len(code) == 0 {
		return false, nil
	}
	subject, err := git(dir, "log", "-1", "--format=%s", commit)
	if err != nil {
		return false, err
	}
	out.Printf("  %s  %s\n", commit, strings.TrimSuffix(subject, "\n"))
	for _, path := range goldens {
		out.Printf("      golden: %s\n", path)
	}
	for _, path := range code {
		out.Printf("      code:   %s\n", path)
	}
	return true, out.Err()
}

func splitFiles(files string) (goldens, code []string) {
	for path := range strings.SplitSeq(files, "\x00") {
		if strings.HasPrefix(path, goldenDir) {
			goldens = append(goldens, path)
		}
		if strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, "_test.go") {
			code = append(code, path)
		}
	}
	return goldens, code
}

func git(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...) //nolint:gosec // arguments never go through a shell
	cmd.Dir = dir
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if name != "GIT_DIR" && name != "GIT_WORK_TREE" && name != "GIT_INDEX_FILE" {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	data, err := cmd.Output()
	if err != nil {
		if exit, ok := err.(*exec.ExitError); ok {
			return string(data), fmt.Errorf("git %s: %s", args[0], strings.TrimSpace(string(exit.Stderr)))
		}
		return string(data), fmt.Errorf("git %s: %w", args[0], err)
	}
	return string(data), nil
}
