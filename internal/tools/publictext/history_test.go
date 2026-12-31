package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPublicTextChecksFilesRemovedFromCommitHistory(t *testing.T) {
	s := newScratch(t)
	s.track(".github")
	s.git("commit", "-qm", "Set up the check")
	base := s.git("rev-parse", "HEAD")
	const path = "notes.md"
	s.write(path, "Temporary note about Zorvath\n")
	s.track(path)
	s.git("commit", "-qm", "Add notes")
	added := s.git("rev-parse", "--short=12", "HEAD")
	if err := os.Remove(filepath.Join(s.dir, path)); err != nil {
		t.Fatal(err)
	}
	s.git("add", "-u")
	s.git("commit", "-qm", "Remove notes")
	s.expect(0, "the current tree is clean")
	s.expect(1, "a name in the removed file", "--commits", base+"..HEAD")
	s.printed("the historical file", "commit "+added+" "+path+":1:Zorvath")
}

func TestPublicTextChecksMergeAgainstItsFirstParent(t *testing.T) {
	s := newScratch(t)
	s.track(".github")
	s.git("commit", "-qm", "Set up the check")
	s.git("branch", "first-parent")
	s.git("checkout", "-qb", "topic")
	const path = "notes.md"
	s.write(path, "Temporary note about Zorvath\n")
	s.track(path)
	s.git("commit", "-qm", "Add notes")
	s.git("checkout", "-q", "first-parent")
	s.git("merge", "--no-ff", "-qm", "Merge notes", "topic")
	merged := s.git("rev-parse", "--short=12", "HEAD")
	s.expect(1, "a name added by the merge", "--commits", "HEAD^!")
	s.printed("the historical file", "commit "+merged+" "+path+":1:Zorvath")
}
