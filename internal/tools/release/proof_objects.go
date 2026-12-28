//go:build !aix

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/gitread"
)

// Object reads bypass replace refs. Callers supply full IDs or HEAD.
func releaseTree(dir, revision string) (string, error) {
	repo, err := gitread.OpenDir(dir)
	if err != nil {
		return "", fmt.Errorf("resolve the release tree: %w", err)
	}
	if proofCommit.MatchString(revision) {
		tree, treeErr := repo.TreeObject(plumbing.NewHash(revision))
		if treeErr == nil {
			return tree.Hash.String(), nil
		}
	}
	commit, err := gitread.Commit(repo, revision)
	if err != nil {
		return "", fmt.Errorf("resolve the release tree: %w", err)
	}
	return commit.TreeHash.String(), nil
}

func proofBlob(dir, revision, path string) ([]byte, error) {
	repo, err := gitread.OpenDir(dir)
	if err != nil {
		return nil, err
	}
	id := plumbing.NewHash(revision)
	tree, err := repo.TreeObject(id)
	if errors.Is(err, plumbing.ErrObjectNotFound) {
		var commit *object.Commit
		commit, err = repo.CommitObject(id)
		if err != nil {
			return nil, err
		}
		tree, err = commit.Tree()
	}
	if err != nil {
		return nil, err
	}
	file, err := tree.File(path)
	if err != nil {
		return nil, err
	}
	body, err := file.Reader()
	if err != nil {
		return nil, err
	}
	defer body.Close()
	return io.ReadAll(body)
}

func proofTree(dir, tree string) ([]byte, error) {
	repo, err := gitread.OpenDir(dir)
	if err != nil {
		return nil, err
	}
	stored, err := repo.Storer.EncodedObject(plumbing.TreeObject, plumbing.NewHash(tree))
	if err != nil {
		return nil, err
	}
	body, err := stored.Reader()
	if err != nil {
		return nil, err
	}
	defer body.Close()
	return io.ReadAll(body)
}

// releaseTags lists the short names of every tag.
func releaseTags(dir string) ([]string, error) {
	repo, err := gitread.OpenDir(dir)
	if err != nil {
		return nil, err
	}
	refs, err := repo.Tags()
	if err != nil {
		return nil, err
	}
	var tags []string
	err = refs.ForEach(func(ref *plumbing.Reference) error {
		tags = append(tags, ref.Name().Short())
		return nil
	})
	return tags, err
}

func proofHasOnlyParent(dir, revision, parent string) (bool, error) {
	repo, err := gitread.OpenDir(dir)
	if err != nil {
		return false, err
	}
	commit, err := repo.CommitObject(plumbing.NewHash(revision))
	if err != nil {
		return false, err
	}
	shallow, err := repo.Storer.Shallow()
	return err == nil && !slices.Contains(shallow, commit.Hash) &&
		slices.Equal(commit.ParentHashes, []plumbing.Hash{plumbing.NewHash(parent)}), err
}

func proofOnRemoteBranch(dir, revision string) (bool, error) {
	repo, err := gitread.OpenDir(dir)
	if err != nil {
		return false, err
	}
	proof, err := repo.CommitObject(plumbing.NewHash(revision))
	if err != nil {
		return false, err
	}
	return gitread.OnRefHistory(repo, proof, func(name plumbing.ReferenceName) bool {
		return strings.HasPrefix(string(name), "refs/remotes/origin/") &&
			name != "refs/remotes/origin/main" && name != "refs/remotes/origin/HEAD"
	})
}

func proofAddsOnlyReceipts(dir, tag, proof string) (bool, error) {
	repo, err := gitread.OpenDir(dir)
	if err != nil {
		return false, err
	}
	left, err := repo.CommitObject(plumbing.NewHash(tag))
	if err != nil {
		return false, err
	}
	right, err := repo.CommitObject(plumbing.NewHash(proof))
	if err != nil {
		return false, err
	}
	changes, err := gitread.Changes(context.Background(), left, right)
	if err != nil {
		return false, err
	}
	if len(changes) != 2 || changes[0].Path != proofDirectory+"hardware.json" ||
		changes[1].Path != proofDirectory+"kind.json" {
		return false, nil
	}
	for _, change := range changes {
		if !change.Before.Hash.IsZero() || change.After.Mode != filemode.Regular {
			return false, nil
		}
	}
	return true, nil
}
