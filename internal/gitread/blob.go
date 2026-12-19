package gitread

import (
	"io"

	"github.com/go-git/go-git/v5/plumbing/object"
)

// Blob returns the bytes stored at path in the commit's tree.
func Blob(commit *object.Commit, path string) ([]byte, error) {
	file, err := commit.File(path)
	if err != nil {
		return nil, err
	}
	reader, err := file.Reader()
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	return io.ReadAll(reader)
}
