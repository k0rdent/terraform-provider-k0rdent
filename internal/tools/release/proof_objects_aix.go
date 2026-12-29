package main

import (
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/execpath"
)

const (
	noReplacementObjects = "--no-replace-objects"
	gitRevisionBoundary  = "--end-of-options"
)

// go-git's filesystem storage uses flock, which x/sys does not expose on AIX.
func proofGit(dir string, cmd *exec.Cmd) ([]byte, error) {
	if len(cmd.Args) < 3 || cmd.Args[0] != "git" || cmd.Args[1] != noReplacementObjects {
		return nil, errors.New("expected git --no-replace-objects before the proof operation")
	}
	if err := execpath.CheckGitOperation(cmd.Args[2:]); err != nil {
		return nil, err
	}
	if err := execpath.Pin(cmd); err != nil {
		return nil, err
	}
	cmd.Dir = dir
	cmd.Env = releaseCheckoutGitEnv(cmd.Environ())
	return cmd.Output()
}

func releaseTree(dir, commit string) (string, error) {
	// #nosec G204 -- proofGit checks the operation and pins the selected Git path to an absolute regular file. One tree revision operand follows --end-of-options and replacements are disabled.
	raw, err := proofGit(dir, exec.Command("git", noReplacementObjects, "rev-parse", "--verify", gitRevisionBoundary, commit+"^{tree}"))
	if err != nil {
		return "", fmt.Errorf("resolve the release tree: %w", err)
	}
	tree := strings.TrimSpace(string(raw))
	if !proofCommit.MatchString(tree) {
		return "", errors.New("could not read the full release tree SHA")
	}
	return tree, nil
}

func proofBlob(dir, revision, path string) ([]byte, error) {
	return proofObject(dir, "blob", revision+":"+path)
}

func proofTree(dir, tree string) ([]byte, error) {
	return proofObject(dir, "tree", tree)
}

func proofObject(dir, kind, object string) ([]byte, error) {
	// #nosec G204 -- proofGit checks the operation and pins the selected Git path to an absolute regular file. The callers fix the object type and the object is one operand after -- with replacements disabled.
	return proofGit(dir, exec.Command("git", noReplacementObjects, "cat-file", kind, "--", object))
}

// releaseTags lists the short names of every tag.
func releaseTags(dir string) ([]string, error) {
	refs, err := proofGit(dir, exec.Command("git", noReplacementObjects, "for-each-ref", "--format=%(refname)", "refs/tags/"))
	if err != nil {
		return nil, err
	}
	var tags []string
	for _, ref := range strings.Fields(string(refs)) {
		tags = append(tags, strings.TrimPrefix(ref, "refs/tags/"))
	}
	return tags, nil
}

func proofHasOnlyParent(dir, proof, tag string) (bool, error) {
	// #nosec G204 -- proofGit checks the operation and pins the selected Git path to an absolute regular file. The proof is one revision after --end-of-options and the parent query is fixed.
	parents, err := proofGit(dir, exec.Command("git", noReplacementObjects, "rev-list", "--parents", "-n", "1", gitRevisionBoundary, proof, "--"))
	return err == nil && slices.Equal(strings.Fields(string(parents)), []string{proof, tag}), err
}

func proofOnRemoteBranch(dir, proof string) (bool, error) {
	// #nosec G204 -- proofGit checks the operation and pins the selected Git path to an absolute regular file. The proof is one --contains=value and the ref prefix and format are fixed.
	refs, err := proofGit(dir, exec.Command("git", noReplacementObjects, "for-each-ref", "--contains="+proof, "--format=%(refname)", "refs/remotes/origin/"))
	if err != nil {
		return false, err
	}
	for _, ref := range strings.Fields(string(refs)) {
		if ref != "refs/remotes/origin/main" && ref != "refs/remotes/origin/HEAD" {
			return true, nil
		}
	}
	return false, nil
}

func proofAddsOnlyReceipts(dir, tag, proof string) (bool, error) {
	// #nosec G204 -- proofGit checks the operation and pins the selected Git path to an absolute regular file. Both revisions follow --end-of-options and the fixed diff flags disable external diffs and replacements.
	diff, err := proofGit(dir, exec.Command("git", noReplacementObjects, "diff-tree", "--no-commit-id", "--no-renames", "--no-ext-diff", "-r", "--raw", "-z", gitRevisionBoundary, tag, proof, "--"))
	if err != nil {
		return false, err
	}
	records := strings.Split(strings.TrimSuffix(string(diff), "\x00"), "\x00")
	if len(records) != 4 {
		return false, nil
	}
	return matchesReceiptAddition(records[0], records[1], "hardware.json") &&
		matchesReceiptAddition(records[2], records[3], "kind.json"), nil
}

func matchesReceiptAddition(record, path, receipt string) bool {
	return path == proofDirectory+receipt && isReceiptAddition(record)
}

func isReceiptAddition(record string) bool {
	fields := strings.Fields(record)
	return len(fields) == 5 && fields[0] == ":000000" && fields[1] == "100644" && fields[4] == "A"
}
