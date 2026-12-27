package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/cliout"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/execpath"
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
	// #nosec G204 G702 -- gitOutput pins the selected Git path to an absolute regular file and checks the operation. The requested revision set is a single operand after --end-of-options, with no pathspecs.
	list, err := gitOutput(dir, exec.Command("git", "rev-list", "--end-of-options", revisions, "--"))
	if err != nil {
		return 2, err
	}
	commits, err := execpath.GitObjectIDs(list)
	if err != nil {
		return 2, err
	}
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
	// #nosec G204 G702 -- inspect checks each commit ID as full hex, and gitOutput checks the operation and pins the selected Git path to an absolute regular file. The parent listing flags are fixed.
	line, err := gitOutput(dir, exec.Command("git", "rev-list", "--parents", "-n", "1", commit, "--"))
	if err != nil {
		return nil, err
	}
	ids, err := execpath.GitObjectIDs(line)
	if err != nil || len(ids) == 0 || ids[0] != commit {
		return nil, fmt.Errorf("git rev-list returned invalid parents for %s", commit)
	}
	return ids[1:], nil
}

func reportCommit(dir, commit string, out *cliout.Writer) (bool, error) {
	parents, err := commitParents(dir, commit)
	if err != nil {
		return false, err
	}
	args := []string{"diff-tree", "--no-commit-id", "--name-only", "--no-renames", "-r", "-z"}
	switch len(parents) {
	case 2:
		// #nosec G204 -- commitParents checks both full hex parent IDs. Git is pinned and receives them after -- with fixed merge-tree flags.
		merged, mergeErr := gitOutput(dir, exec.Command("git", "merge-tree", "--write-tree", "--no-messages", "--", parents[0], parents[1]))
		treeLine, _, _ := strings.Cut(merged, "\n")
		if treeLine == "" && mergeErr != nil {
			return false, mergeErr
		}
		tree, idErr := execpath.GitObjectID(treeLine)
		if idErr != nil {
			return false, idErr
		}
		args = append(args, tree, commit)
	case 1:
		args = append(args, commit)
	case 0:
		args = append(args, "--root", commit)
	default:
		args = append(args, "--cc", commit)
	}
	// #nosec G204 -- reportCommit fixes the diff-tree flags and validates the full hex tree and commit IDs before using them. gitOutput pins the selected Git path to an absolute regular file.
	files, err := gitOutput(dir, exec.Command("git", append(args, "--")...))
	if err != nil {
		return false, err
	}
	goldens, code := splitFiles(files)
	if len(goldens) == 0 || len(code) == 0 {
		return false, nil
	}
	// #nosec G204 G702 -- inspect checks the full hex commit ID. gitOutput pins the selected Git path to an absolute regular file and the single revision operand follows --end-of-options.
	subject, err := gitOutput(dir, exec.Command("git", "log", "-1", "--format=%s", "--end-of-options", commit, "--"))
	if err != nil {
		return false, err
	}
	out.Printf("  %s  %s\n", commit, strings.TrimSuffix(subject, "\n"))
	for _, path := range goldens {
		out.Printf("      golden: %q\n", path)
	}
	for _, path := range code {
		out.Printf("      code:   %q\n", path)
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

func gitOutput(dir string, cmd *exec.Cmd) (string, error) {
	if err := execpath.CheckGitOperation(cmd.Args[1:]); err != nil {
		return "", err
	}
	if err := execpath.Pin(cmd); err != nil {
		return "", err
	}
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
			return string(data), fmt.Errorf("git %s: %s", cmd.Args[1], strings.TrimSpace(string(exit.Stderr)))
		}
		return string(data), fmt.Errorf("git %s: %w", cmd.Args[1], err)
	}
	return string(data), nil
}
