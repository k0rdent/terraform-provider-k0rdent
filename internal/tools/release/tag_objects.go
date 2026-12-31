//go:build !aix

package main

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/gitread"
)

func (v tagValidation) tagCommit(tag string) (string, error) {
	ref := tagRefPrefix + tag
	repo, err := gitread.OpenDir(v.dir)
	if err != nil {
		return "", err
	}
	commit, err := exactRefCommit(repo, ref)
	if errors.Is(err, errAmbiguousRef) {
		return "", fmt.Errorf("git rev-parse --verify --quiet %s^{commit}: %w", ref, err)
	}
	if err != nil {
		return "", err
	}
	return commit.Hash.String(), nil
}

func (v tagValidation) tagObjectID(tag string) (string, error) {
	repo, err := gitread.OpenDir(v.dir)
	if err != nil {
		return "", err
	}
	ref, err := repo.Reference(plumbing.ReferenceName(tagRefPrefix+tag), true)
	if err != nil {
		return "", err
	}
	return ref.Hash().String(), nil
}

func exactRefCommit(repo *git.Repository, name string) (*object.Commit, error) {
	if _, err := repo.Reference(plumbing.ReferenceName(name), true); err != nil {
		return nil, err
	}
	// Git warns when any other DWIM candidate also names a reference, even
	// when the caller passed the full name of the intended reference.
	for _, candidate := range []string{"refs/" + name, tagRefPrefix + name,
		"refs/heads/" + name, "refs/remotes/" + name, "refs/remotes/" + name + "/HEAD"} {
		if _, err := repo.Reference(plumbing.ReferenceName(candidate), true); err == nil {
			return nil, errAmbiguousRef
		} else if !errors.Is(err, plumbing.ErrReferenceNotFound) {
			return nil, err
		}
	}
	return gitread.Commit(repo, name)
}

func (v tagValidation) firstParentHistory(ref string) (string, error) {
	repo, err := gitread.OpenDir(v.dir)
	if err != nil {
		return "", err
	}
	head, err := exactRefCommit(repo, ref)
	if errors.Is(err, errAmbiguousRef) {
		return "", fmt.Errorf("git rev-list --first-parent %s: %w", ref, err)
	}
	if err != nil {
		return "", err
	}
	return firstParentCommits(repo, head)
}

func (v tagValidation) firstParentFromHash(hash string) (string, error) {
	repo, err := gitread.OpenDir(v.dir)
	if err != nil {
		return "", err
	}
	head, err := repo.CommitObject(plumbing.NewHash(hash))
	if err != nil {
		return "", err
	}
	return firstParentCommits(repo, head)
}

func firstParentCommits(repo *git.Repository, head *object.Commit) (string, error) {
	shallow, err := repo.Storer.Shallow()
	if err != nil {
		return "", err
	}
	var hashes []string
	for {
		hashes = append(hashes, head.Hash.String())
		if len(head.ParentHashes) == 0 || slices.Contains(shallow, head.Hash) {
			return strings.Join(hashes, "\n"), nil
		}
		head, err = repo.CommitObject(head.ParentHashes[0])
		if err != nil {
			return "", err
		}
	}
}

func (v tagValidation) tagAncestor(commit, head string) bool {
	repo, err := gitread.OpenDir(v.dir)
	if err != nil {
		return false
	}
	tip, err := repo.CommitObject(plumbing.NewHash(head))
	if err != nil {
		return false
	}
	found, err := gitread.OnHistory(repo, tip, plumbing.NewHash(commit))
	return err == nil && found
}
