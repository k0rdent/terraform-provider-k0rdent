// Package gitread reads the Git objects used by repository checks.
package gitread

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/storer"
)

// Open discovers a repository from dir, including linked worktrees. A set
// GIT_DIR names the repository instead.
func Open(dir string) (*git.Repository, error) {
	if dir == "" {
		dir = "."
	}
	options := &git.PlainOpenOptions{DetectDotGit: true, EnableDotGitCommonDir: true}
	if gitDir := os.Getenv("GIT_DIR"); gitDir != "" {
		if !filepath.IsAbs(gitDir) {
			gitDir = filepath.Join(dir, gitDir)
		}
		dir = gitDir
		options.DetectDotGit = false
	}
	return git.PlainOpenWithOptions(dir, options)
}

// OpenDir discovers the repository holding dir and ignores GIT_DIR, so an
// inherited environment can't point a release gate at another repository.
func OpenDir(dir string) (*git.Repository, error) {
	if dir == "" {
		dir = "."
	}
	return git.PlainOpenWithOptions(dir, &git.PlainOpenOptions{DetectDotGit: true, EnableDotGitCommonDir: true})
}

// Commit resolves a revision to a commit, peeling an annotated tag if needed.
func Commit(repo *git.Repository, revision string) (*object.Commit, error) {
	hash, err := repo.ResolveRevision(plumbing.Revision(revision))
	if err != nil {
		return nil, err
	}
	return repo.CommitObject(*hash)
}

// Change is an added, deleted or changed path in a pair of commit trees.
type Change struct {
	Path   string
	Before object.TreeEntry
	After  object.TreeEntry
}

// Changes lists paths in Git's name order without detecting renames.
func Changes(ctx context.Context, before, after *object.Commit) ([]Change, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	left, err := before.Tree()
	if err != nil {
		return nil, err
	}
	right, err := after.Tree()
	if err != nil {
		return nil, err
	}
	entries, err := object.DiffTreeContext(ctx, left, right)
	if err != nil {
		return nil, err
	}
	changes := make([]Change, 0, len(entries))
	for _, entry := range entries {
		name := entry.To.Name
		if name == "" {
			name = entry.From.Name
		}
		changes = append(changes, Change{name, entry.From.TreeEntry, entry.To.TreeEntry})
	}
	slices.SortFunc(changes, func(a, b Change) int {
		return strings.Compare(a.Path, b.Path)
	})
	return changes, nil
}

// OnRefHistory reports whether a selected reference can reach commit.
// A shallow boundary has no visible parents, as in Git's revision walks.
func OnRefHistory(repo *git.Repository, commit *object.Commit, match func(plumbing.ReferenceName) bool) (bool, error) {
	shallow, err := repo.Storer.Shallow()
	if err != nil {
		return false, err
	}
	refs, err := repo.References()
	if err != nil {
		return false, err
	}
	defer refs.Close()
	seen := map[plumbing.Hash]bool{}
	found := false
	err = refs.ForEach(func(ref *plumbing.Reference) error {
		if !match(ref.Name()) {
			return nil
		}
		head, resolveErr := Commit(repo, string(ref.Name()))
		if resolveErr != nil {
			return resolveErr
		}
		var walkErr error
		found, walkErr = onHistory(repo, head.Hash, commit.Hash, shallow, seen)
		if walkErr == nil && found {
			return storer.ErrStop
		}
		return walkErr
	})
	return found, err
}

// OnHistory checks reachability starting at head, respecting shallow boundaries.
func OnHistory(repo *git.Repository, head *object.Commit, target plumbing.Hash) (bool, error) {
	shallow, err := repo.Storer.Shallow()
	if err != nil {
		return false, err
	}
	return onHistory(repo, head.Hash, target, shallow, map[plumbing.Hash]bool{})
}

func onHistory(repo *git.Repository, head, target plumbing.Hash, shallow []plumbing.Hash, seen map[plumbing.Hash]bool) (bool, error) {
	pending := []plumbing.Hash{head}
	for len(pending) > 0 {
		at := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if at == target {
			return true, nil
		}
		if seen[at] || slices.Contains(shallow, at) {
			continue
		}
		node, err := repo.CommitObject(at)
		if err != nil {
			return false, err
		}
		seen[at] = true
		pending = append(pending, node.ParentHashes...)
	}
	return false, nil
}
