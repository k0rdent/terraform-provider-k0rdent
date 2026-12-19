package gitread

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
)

func TestReadCommitTreesWithoutRenameDetection(t *testing.T) {
	t.Setenv("GIT_DIR", "")
	dir := t.TempDir()
	repo, err := git.PlainInit(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	work, err := repo.Worktree()
	if err != nil {
		t.Fatal(err)
	}
	author := &object.Signature{Name: "Fixture", Email: "fixture@example.invalid", When: time.Unix(1, 0).UTC()}
	addFile := func(name string) {
		t.Helper()
		if writeErr := os.WriteFile(filepath.Join(dir, name), []byte("same contents\n"), 0o600); writeErr != nil {
			t.Fatal(writeErr)
		}
		if _, addErr := work.Add(name); addErr != nil {
			t.Fatal(addErr)
		}
	}

	addFile("old")
	base, err := work.Commit("add old", &git.CommitOptions{Author: author})
	if err != nil {
		t.Fatal(err)
	}
	if _, tagErr := repo.CreateTag("base", base, &git.CreateTagOptions{Tagger: author, Message: "base"}); tagErr != nil {
		t.Fatal(tagErr)
	}
	if _, removeErr := work.Remove("old"); removeErr != nil {
		t.Fatal(removeErr)
	}
	addFile("new")
	if _, commitErr := work.Commit("rename old", &git.CommitOptions{Author: author}); commitErr != nil {
		t.Fatal(commitErr)
	}

	nested := filepath.Join(dir, "nested")
	if mkdirErr := os.Mkdir(nested, 0o700); mkdirErr != nil {
		t.Fatal(mkdirErr)
	}
	repo, err = Open(nested)
	if err != nil {
		t.Fatal(err)
	}
	before, err := Commit(repo, "refs/tags/base")
	if err != nil {
		t.Fatal(err)
	}
	after, err := Commit(repo, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	changes, err := Changes(t.Context(), before, after)
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 2 || changes[0].Path != "new" || changes[1].Path != "old" {
		t.Fatalf("changes = %+v, want an addition and deletion in name order", changes)
	}
	if changes[0].Before.Hash != plumbing.ZeroHash || changes[0].After.Hash == plumbing.ZeroHash ||
		changes[1].Before.Hash != changes[0].After.Hash || changes[1].After.Hash != plumbing.ZeroHash {
		t.Fatalf("changes = %+v, want the same blob added and deleted", changes)
	}
	reachable, err := OnHistory(repo, after, before.Hash)
	if err != nil || !reachable {
		t.Fatalf("base tag reachable from HEAD = %t, %v", reachable, err)
	}
}
