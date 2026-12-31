package provider

import (
	"io"
	"io/fs"
	"testing"
	"testing/fstest"
)

func TestAliasPlanNeedsACompleteListing(t *testing.T) {
	t.Parallel()
	const dir, pid, place = "object", "1", "place"
	files := fstest.MapFS{
		dir + "/k-2-" + place: {},
		dir + "/r-2-":         {},
	}
	wants := []aliasPlan{aliasKeeps}
	partial := interruptedAliasListing{MapFS: files}
	if got := readAliasPlan(t.Context(), partial, dir, pid, place, wants); got != 0 {
		t.Errorf("incomplete listing matched %q, want no match", got)
	}
	if got := readAliasPlan(t.Context(), files, dir, pid, place, wants); got != 0 {
		t.Errorf("listing an object read by one alias matched %q, want no match", got)
	}
	files[dir+"/r-"+pid+"-"] = &fstest.MapFile{}
	if got := readAliasPlan(t.Context(), files, dir, pid, place, wants); got != aliasKeeps {
		t.Errorf("listing an object read by both aliases matched %q, want %q", got, aliasKeeps)
	}
}

type interruptedAliasListing struct {
	fstest.MapFS
}

func (files interruptedAliasListing) ReadDir(name string) ([]fs.DirEntry, error) {
	entries, err := files.MapFS.ReadDir(name)
	if err != nil {
		return entries, err
	}
	return entries[:1], io.ErrUnexpectedEOF
}
