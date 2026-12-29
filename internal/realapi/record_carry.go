package realapi

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os/exec"
	"slices"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/hardwareset"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/tools/releasenotes"
)

const releaseTagPrefix = "refs/tags/"

// recordCarriedFrom returns the previous release if the hardware record matches
// the published one and no later change requires the step that generated it.
// Otherwise it returns "".
func recordCarriedFrom(tree string) (string, error) {
	changelog, err := readTreeFile(tree, "CHANGELOG.md")
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	releases := releasenotes.Releases(changelog)
	if len(releases) == 0 {
		return "", nil
	}
	trees, err := releaseTrees(tree)
	if err != nil {
		return "", err
	}
	version := "v" + releases[0]
	since := hardwareset.Previous(slices.Collect(maps.Keys(trees)), version)
	if since == "" {
		return "", nil
	}
	changed, err := changedSince(tree, trees[since])
	if err != nil {
		return "", fmt.Errorf("compare with %s: %w", since, err)
	}
	plan := hardwareset.New(version, since, changed)
	if slices.Contains(changed, hwRecordFile) || plan.Runs(plan.Type, hardwareset.Rest) {
		return "", nil
	}
	return since, nil
}

// releaseTrees maps each tag to the tree it released.
func releaseTrees(tree string) (map[string]string, error) {
	refs, err := recordGitOutput(tree, exec.Command("git", "for-each-ref", "--format=%(refname) %(tree)%(*tree)", releaseTagPrefix))
	if err != nil {
		return nil, fmt.Errorf("list the earlier releases: %w", err)
	}
	trees := map[string]string{}
	for line := range strings.Lines(refs) {
		if ref, released, ok := strings.Cut(strings.TrimSpace(line), " "); ok {
			trees[strings.TrimPrefix(ref, releaseTagPrefix)] = released
		}
	}
	return trees, nil
}

// changedSince lists the paths that differ from the released tree, with the
// ones that aren't committed yet.
func changedSince(tree, released string) ([]string, error) {
	head, err := recordGitOutput(tree, exec.Command("git", "rev-parse", "HEAD^{tree}"))
	if err != nil {
		return nil, err
	}
	pair := released + " " + strings.TrimSpace(head) + "\n"
	compare := exec.Command("git", "diff-tree", "-r", "-z", "--stdin", "--name-only", "--no-renames", "--no-ext-diff")
	compare.Stdin = strings.NewReader(pair)
	committed, err := recordGitOutput(tree, compare)
	if err != nil {
		return nil, err
	}
	// Git repeats the pair before the paths.
	names, ok := strings.CutPrefix(committed, pair)
	if !ok {
		return nil, errors.New("git diff-tree didn't compare the two trees")
	}
	for _, cmd := range []*exec.Cmd{
		exec.Command("git", "diff", "--name-only", "--no-renames", "--no-ext-diff", "-z", "HEAD", "--"),
		exec.Command("git", "ls-files", "--others", "--exclude-standard", "-z"),
	} {
		more, err := recordGitOutput(tree, cmd)
		if err != nil {
			return nil, err
		}
		names += more
	}
	return strings.FieldsFunc(names, func(r rune) bool { return r == 0 }), nil
}
