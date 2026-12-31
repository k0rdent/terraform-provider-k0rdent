package provider

import (
	"io"
	"io/fs"
	"testing"
	"testing/fstest"
)

func TestAliasPlanUsesTwoReadsInAPartialListing(t *testing.T) {
	t.Parallel()
	const dir, pid, place = "object", "1", "place"
	files := fstest.MapFS{
		dir + "/k-2-" + place: {},
		dir + "/r-1-":         {},
		dir + "/r-2-":         {},
		dir + "/x-2-" + place: {},
	}
	for _, tc := range []struct {
		name string
		read int
		want aliasPlan
	}{
		{"no reads", 1, 0},
		{"one read", 2, 0},
		{"two reads", 3, aliasKeeps},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			partial := aliasEntriesBeforeError{MapFS: files, read: tc.read}
			if got := readAliasPlan(t.Context(), partial, dir, pid, place, []aliasPlan{aliasKeeps}); got != tc.want {
				t.Errorf("partial listing matched %q, want %q", got, tc.want)
			}
		})
	}
}

type aliasEntriesBeforeError struct {
	fstest.MapFS
	read int
}

func (files aliasEntriesBeforeError) ReadDir(name string) ([]fs.DirEntry, error) {
	entries, err := files.MapFS.ReadDir(name)
	if err != nil {
		return entries, err
	}
	return entries[:files.read], io.ErrUnexpectedEOF
}
