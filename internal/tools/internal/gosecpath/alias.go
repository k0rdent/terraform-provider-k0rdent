// Package gosecpath gives gosec a short working directory for loading large Go packages.
package gosecpath

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"runtime"
)

// Alias returns a short symlink to the checkout.
// gosec gives go/packages each absolute path. A short alias keeps the file
// list in one loader batch even for the provider's largest package.
func Alias(tree string) (string, func(), error) {
	if runtime.GOOS == "windows" {
		return tree, func() {
			// Windows scans the checkout directly, so there is no alias to remove.
		}, nil
	}
	for range 4 {
		var suffix [3]byte
		if _, err := rand.Read(suffix[:]); err != nil {
			return "", nil, err
		}
		alias := filepath.Join("/tmp", base64.RawURLEncoding.EncodeToString(suffix[:]))
		err := os.Symlink(tree, alias)
		if err == nil {
			return alias, func() { _ = os.Remove(alias) }, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return "", nil, err
		}
	}
	return "", nil, errors.New("could not allocate a short gosec source path")
}
