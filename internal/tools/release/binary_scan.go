package main

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

func recordReleaseBinaryHashes(dist, version, manifest string) error {
	if !semver.MatchString("v" + version) {
		return fmt.Errorf("invalid release version %q", version)
	}
	root, err := os.OpenRoot(dist)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	var contents strings.Builder
	for _, platform := range releasePlatforms {
		name := providerName + "_v" + version + platform.binarySuffix
		digest, err := platformBinaryDigest(root, platform.name, name)
		if err != nil {
			return err
		}
		fmt.Fprintf(&contents, "%s  %s/%s\n", digest, platform.name, name)
	}
	out, openErr := os.OpenRoot(filepath.Dir(manifest))
	if openErr != nil {
		return openErr
	}
	defer func() { _ = out.Close() }()
	return out.WriteFile(filepath.Base(manifest), []byte(contents.String()), 0o600)
}

func platformBinaryDigest(dist *os.Root, platform, binary string) (string, error) {
	matches, err := fs.Glob(dist.FS(), "*_"+platform+"_*/"+binary)
	if err != nil {
		return "", err
	}
	if len(matches) != 1 {
		return "", fmt.Errorf("expected one %s binary named %s, found %d", platform, binary, len(matches))
	}
	return releaseDigest(dist, matches[0])
}
