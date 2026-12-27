package main

import (
	"archive/zip"
	"bufio"
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/cliout"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/quiet"
)

const providerName = "terraform-provider-k0rdent"

var releasePlatforms = []string{"darwin_amd64", "darwin_arm64", "linux_amd64", "linux_arm64", "windows_amd64"}

func validateArtifacts(root, dir string, e env, stdout *cliout.Writer) error {
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return fmt.Errorf("%s does not exist", dir)
	}
	requireSignature := cmp.Or(e["REQUIRE_SIGNATURE"], "true")
	if requireSignature != "true" && requireSignature != "false" {
		return errors.New("REQUIRE_SIGNATURE must be true or false")
	}

	version, expected, err := verifyArchives(dir)
	if err != nil {
		return err
	}
	if want := e["EXPECTED_VERSION"]; want != "" && version != want {
		return fmt.Errorf("archives have version %s, expected %s", version, want)
	}
	checksums, err := verifyReleaseFiles(root, dir, version, expected, stdout)
	if err != nil {
		return err
	}
	if requireSignature == "true" {
		if err := verifyReleaseSignature(dir, checksums, e); err != nil {
			return err
		}
	}
	stdout.Printf("release artifact validation: verified %d archives, %s, and signature requirement=%s\n", len(releasePlatforms), checksums, requireSignature)
	return nil
}

func verifyArchives(dir string) (string, []string, error) {
	archives, err := filepath.Glob(filepath.Join(dir, providerName+"_*.zip"))
	if err != nil {
		return "", nil, err
	}
	if len(archives) != len(releasePlatforms) {
		names := make([]string, len(archives))
		for i, a := range archives {
			names[i] = "  " + filepath.Base(a)
		}
		return "", nil, fmt.Errorf("expected %d provider archives, found %d\n%s", len(releasePlatforms), len(archives), strings.Join(names, "\n"))
	}

	var version string
	var expected []string
	for _, platform := range releasePlatforms {
		archive, v, err := platformArchive(archives, platform)
		if err != nil {
			return "", nil, err
		}
		name := filepath.Base(archive)
		version = cmp.Or(version, v)
		if version != v {
			return "", nil, fmt.Errorf("%s has version %s, expected %s", name, v, version)
		}
		sbom := name + ".sbom.json"
		if err := verifyPlatformFiles(dir, archive, sbom, platform, version); err != nil {
			return "", nil, err
		}
		expected = append(expected, name, sbom)
	}
	return version, expected, nil
}

func platformArchive(archives []string, platform string) (path, version string, err error) {
	for _, archive := range archives {
		candidate := filepath.Base(archive)
		v, matches := strings.CutSuffix(strings.TrimPrefix(candidate, providerName+"_"), "_"+platform+".zip")
		if !matches {
			continue
		}
		if path != "" {
			return "", "", fmt.Errorf("expected one archive for %s", platform)
		}
		path, version = archive, v
	}
	switch {
	case path == "":
		return "", "", fmt.Errorf("expected one archive for %s", platform)
	case version == "":
		return "", "", fmt.Errorf("could not determine version from %s", filepath.Base(path))
	default:
		return path, version, nil
	}
}

func verifyPlatformFiles(dir, archive, sbom, platform, version string) error {
	if info, err := os.Stat(filepath.Join(dir, sbom)); err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("missing %s", sbom)
	}
	return verifyArchive(archive, filepath.Base(archive), platform, version)
}

var providerBinary = regexp.MustCompile(`^` + regexp.QuoteMeta(providerName) + `_v.+(\.exe)?$`)

func verifyArchive(path, name, platform, version string) error {
	binary := providerName + "_v" + version
	if strings.HasPrefix(platform, "windows_") {
		binary += ".exe"
	}
	zr, err := zip.OpenReader(path)
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	defer func() { _ = zr.Close() }()
	var binaries []string
	for _, f := range zr.File {
		if providerBinary.MatchString(f.Name) {
			binaries = append(binaries, f.Name)
		}
	}
	if len(binaries) != 1 || binaries[0] != binary {
		return fmt.Errorf("%s does not contain %s", name, binary)
	}
	return nil
}

func verifyReleaseFiles(root, dir, version string, expected []string, stdout *cliout.Writer) (string, error) {
	manifest := providerName + "_" + version + "_manifest.json"
	got, err := os.ReadFile(filepath.Join(dir, manifest))                                   //nolint:gosec // a file in the release directory
	committed, cerr := os.ReadFile(filepath.Join(root, "terraform-registry-manifest.json")) //nolint:gosec // the repository's own file
	if err != nil || cerr != nil || !bytes.Equal(got, committed) {
		return "", fmt.Errorf("%s is missing or differs from terraform-registry-manifest.json", manifest)
	}
	expected = append(expected, manifest)

	checksums := providerName + "_" + version + "_SHA256SUMS"
	sums, err := filepath.Glob(filepath.Join(dir, providerName+"_*_SHA256SUMS"))
	if err != nil {
		return "", err
	}
	if len(sums) != 1 || filepath.Base(sums[0]) != checksums {
		return "", fmt.Errorf("expected only %s", checksums)
	}
	listed, err := verifyChecksums(dir, checksums, stdout)
	if err != nil {
		return "", err
	}
	slices.Sort(listed)
	slices.Sort(expected)
	if !slices.Equal(listed, expected) {
		return "", fmt.Errorf("%s must cover exactly the five release archives, their five SBOMs and the registry manifest\nwant:\n  %s\nlisted:\n  %s",
			checksums, strings.Join(expected, "\n  "), strings.Join(listed, "\n  "))
	}
	return checksums, nil
}

func verifyReleaseSignature(dir, checksums string, e env) error {
	signature := filepath.Join(dir, checksums+".sig")
	if _, err := os.Stat(signature); err != nil {
		return fmt.Errorf("missing detached signature %s", filepath.Base(signature))
	}
	// A bare --verify passes for any key in the keyring, so the VALIDSIG
	// status line is matched against the release key: its first field is
	// the signing subkey, its last the primary key.
	if e["GPG_KEY_FINGERPRINT"] == "" {
		return errors.New("GPG_KEY_FINGERPRINT is not set, so the signature cannot be bound to the release key")
	}
	fingerprint := strings.ToUpper(strings.ReplaceAll(e["GPG_KEY_FINGERPRINT"], " ", ""))
	status, _ := quiet.Run(e.list(), "", "gpg", "--batch", "--status-fd=1", "--verify", signature, filepath.Join(dir, checksums))
	if !validSig([]byte(status), fingerprint) {
		return fmt.Errorf("%s does not carry a valid signature from %s", filepath.Base(signature), fingerprint)
	}
	return nil
}

func validSig(status []byte, fingerprint string) bool {
	return validSigFields(status, func(f []string) bool { return f[2] == fingerprint || f[len(f)-1] == fingerprint }) != nil
}

func verifyChecksums(dir, name string, stdout *cliout.Writer) ([]string, error) {
	f, err := os.Open(filepath.Join(dir, name)) //nolint:gosec // a file in the release directory
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	var listed []string
	failed := 0
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) != 2 {
			continue
		}
		file := strings.TrimPrefix(fields[1], "*")
		listed = append(listed, file)
		raw, err := os.ReadFile(filepath.Join(dir, file)) //nolint:gosec // a file the checksums name
		sum := sha256.Sum256(raw)
		if err != nil || hex.EncodeToString(sum[:]) != strings.ToLower(fields[0]) {
			stdout.Printf("%s: FAILED\n", file)
			failed++
			continue
		}
		stdout.Printf("%s: OK\n", file)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if failed > 0 {
		return nil, fmt.Errorf("%d file(s) in %s don't match their checksum", failed, name)
	}
	return listed, nil
}
