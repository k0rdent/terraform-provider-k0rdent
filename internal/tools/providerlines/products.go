package main

import (
	"errors"
	"io/fs"
	"strings"
)

const (
	sdkClient = "sdkClient"
	sdkFake   = "sdkFake"
)

func sdkLineScope(name string) string {
	switch {
	case strings.HasPrefix(name, "internal/k0rdent/fake/"):
		return sdkFake
	case strings.HasPrefix(name, "internal/k0rdent/"):
		return sdkClient
	default:
		return ""
	}
}

func testedAttributes(tree fs.FS) (int, error) {
	const evidence = "ci/tested-resource-attributes.tsv"
	raw, err := fs.ReadFile(tree, evidence)
	if errors.Is(err, fs.ErrNotExist) {
		// Peer trees do not ship our tested-attribute evidence.
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	seen := map[string]bool{}
	for line := range strings.SplitSeq(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && !strings.HasPrefix(fields[0], "#") {
			seen[fields[0]+"\t"+fields[1]] = true
		}
	}
	return len(seen), nil
}
